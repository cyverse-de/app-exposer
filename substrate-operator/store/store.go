// Package store keeps substrate-operator's per-analysis records. Substrate
// resources carry no labels, so the operator records each analysis's identity
// and settings itself, one ConfigMap per analysis in its own namespace.
package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/cyverse-de/app-exposer/common"
	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

const (
	managedByLabel  = "app.kubernetes.io/managed-by"
	managedByValue  = "substrate-operator"
	analysisIDLabel = "analysis-id"
	recordKey       = "analysis.json"
	namePrefix      = "analysis-"
	// lastActivityAnnotation holds the record's LastActivity. It lives outside
	// the record's JSON so a replica can update it with a small patch.
	lastActivityAnnotation = "substrate-operator.cyverse.org/last-activity"
	// resumeHoldAnnotation holds the record's ResumeHold, for the same reason.
	resumeHoldAnnotation = "substrate-operator.cyverse.org/resume-hold"

	// ResumeHoldTimeLimit is the hold the DE places on an analysis it
	// suspends at its time limit.
	ResumeHoldTimeLimit = "time-limit"
)

var log = common.Log

// Record is what the operator knows about an analysis beyond Substrate's view.
type Record struct {
	AnalysisID   opapi.AnalysisID `json:"analysisID"`
	ExternalID   opapi.ExternalID `json:"externalID"`
	UserID       string           `json:"userID"`
	Username     string           `json:"username"`
	AppID        string           `json:"appID"`
	AppName      string           `json:"appName"`
	AnalysisName string           `json:"analysisName"`
	Subdomain    string           `json:"subdomain"`
	CreatedAt    time.Time        `json:"createdAt"`

	Atespace string `json:"atespace"`
	Actor    string `json:"actor"`
	Template string `json:"template"`

	AllowedUsers []string `json:"allowedUsers"`
	// IdleTimeoutSeconds is the spec's idle-suspend setting; nil means the
	// operator default.
	IdleTimeoutSeconds *int                   `json:"idleTimeoutSeconds,omitempty"`
	Resources          opapi.GrantedResources `json:"resources"`
	// AppPort is the app container's port, which the edge proxy connects to.
	AppPort int `json:"appPort"`

	// LastActivity is the latest user traffic any replica has recorded for
	// the analysis; zero if none yet.
	LastActivity time.Time `json:"-"`

	// ResumeHold, when set, names why user traffic mustn't resume the
	// analysis; only the API's resume does, and it clears the hold.
	ResumeHold string `json:"-"`
}

// NotFoundError reports that no record exists for an analysis.
type NotFoundError struct {
	AnalysisID opapi.AnalysisID
}

func (e *NotFoundError) Error() string {
	return fmt.Sprintf("no record for analysis %s", e.AnalysisID)
}

// ConfigMaps stores records as ConfigMaps in one namespace.
type ConfigMaps struct {
	client    kubernetes.Interface
	namespace string
}

// NewConfigMaps returns a store backed by ConfigMaps in namespace.
func NewConfigMaps(client kubernetes.Interface, namespace string) *ConfigMaps {
	return &ConfigMaps{client: client, namespace: namespace}
}

func configMapName(id opapi.AnalysisID) string {
	return namePrefix + string(id)
}

func (s *ConfigMaps) configMap(r *Record) (*corev1.ConfigMap, error) {
	data, err := json.Marshal(r)
	if err != nil {
		return nil, fmt.Errorf("encoding record for analysis %s: %w", r.AnalysisID, err)
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      configMapName(r.AnalysisID),
			Namespace: s.namespace,
			Labels: map[string]string{
				managedByLabel:  managedByValue,
				analysisIDLabel: string(r.AnalysisID),
			},
		},
		Data: map[string]string{recordKey: string(data)},
	}
	if !r.LastActivity.IsZero() || r.ResumeHold != "" {
		cm.Annotations = map[string]string{}
	}
	if !r.LastActivity.IsZero() {
		cm.Annotations[lastActivityAnnotation] = r.LastActivity.UTC().Format(time.RFC3339)
	}
	if r.ResumeHold != "" {
		cm.Annotations[resumeHoldAnnotation] = r.ResumeHold
	}
	return cm, nil
}

// Put creates or replaces the record for r.AnalysisID. Replacing it leaves
// the last-activity and resume-hold annotations alone: other replicas patch
// them, and r may hold older values.
func (s *ConfigMaps) Put(ctx context.Context, r *Record) error {
	cm, err := s.configMap(r)
	if err != nil {
		return err
	}
	cms := s.client.CoreV1().ConfigMaps(s.namespace)
	_, err = cms.Create(ctx, cm, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		var patch []byte
		patch, err = json.Marshal(map[string]any{
			"metadata": map[string]any{"labels": cm.Labels},
			"data":     cm.Data,
		})
		if err != nil {
			return fmt.Errorf("encoding the record patch for analysis %s: %w", r.AnalysisID, err)
		}
		_, err = cms.Patch(ctx, cm.Name, types.MergePatchType, patch, metav1.PatchOptions{})
	}
	if err != nil {
		return fmt.Errorf("storing record for analysis %s: %w", r.AnalysisID, err)
	}
	return nil
}

// Get returns the record for id, or a *NotFoundError.
func (s *ConfigMaps) Get(ctx context.Context, id opapi.AnalysisID) (*Record, error) {
	cm, err := s.client.CoreV1().ConfigMaps(s.namespace).Get(ctx, configMapName(id), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, &NotFoundError{AnalysisID: id}
	}
	if err != nil {
		return nil, fmt.Errorf("reading record for analysis %s: %w", id, err)
	}
	return decode(cm)
}

// List returns every record.
func (s *ConfigMaps) List(ctx context.Context) ([]Record, error) {
	cms, err := s.client.CoreV1().ConfigMaps(s.namespace).List(ctx, metav1.ListOptions{
		LabelSelector: managedByLabel + "=" + managedByValue,
	})
	if err != nil {
		return nil, fmt.Errorf("listing analysis records: %w", err)
	}
	records := make([]Record, 0, len(cms.Items))
	for i := range cms.Items {
		r, err := decode(&cms.Items[i])
		if err != nil {
			return nil, err
		}
		records = append(records, *r)
	}
	return records, nil
}

// Delete removes the record for id. Deleting a missing record succeeds.
func (s *ConfigMaps) Delete(ctx context.Context, id opapi.AnalysisID) error {
	err := s.client.CoreV1().ConfigMaps(s.namespace).Delete(ctx, configMapName(id), metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("deleting record for analysis %s: %w", id, err)
	}
	return nil
}

// SetLastActivity records user traffic for an analysis. It patches only the
// annotation, so it can't overwrite a concurrent change to the record, and
// setting it on a deleted analysis succeeds.
func (s *ConfigMaps) SetLastActivity(ctx context.Context, id opapi.AnalysisID, t time.Time) error {
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": map[string]string{
		lastActivityAnnotation: t.UTC().Format(time.RFC3339),
	}}})
	if err != nil {
		return fmt.Errorf("encoding the activity patch for analysis %s: %w", id, err)
	}
	_, err = s.client.CoreV1().ConfigMaps(s.namespace).Patch(ctx, configMapName(id), types.MergePatchType, patch, metav1.PatchOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("recording activity for analysis %s: %w", id, err)
	}
	return nil
}

// SetResumeHold places a resume hold on an analysis, or clears it when reason
// is empty. Like SetLastActivity it patches only its annotation, so every
// replica sees the change on its next read. A missing record is a
// *NotFoundError.
func (s *ConfigMaps) SetResumeHold(ctx context.Context, id opapi.AnalysisID, reason string) error {
	// A null in a merge patch removes the annotation.
	var value any
	if reason != "" {
		value = reason
	}
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": map[string]any{
		resumeHoldAnnotation: value,
	}}})
	if err != nil {
		return fmt.Errorf("encoding the resume hold patch for analysis %s: %w", id, err)
	}
	_, err = s.client.CoreV1().ConfigMaps(s.namespace).Patch(ctx, configMapName(id), types.MergePatchType, patch, metav1.PatchOptions{})
	if apierrors.IsNotFound(err) {
		return &NotFoundError{AnalysisID: id}
	}
	if err != nil {
		return fmt.Errorf("setting the resume hold for analysis %s: %w", id, err)
	}
	return nil
}

func decode(cm *corev1.ConfigMap) (*Record, error) {
	var r Record
	if err := json.Unmarshal([]byte(cm.Data[recordKey]), &r); err != nil {
		return nil, fmt.Errorf("decoding record in ConfigMap %s; it was probably edited by hand: %w", cm.Name, err)
	}
	if v, ok := cm.Annotations[lastActivityAnnotation]; ok {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			// Losing the time only makes the analysis look idle sooner.
			log.Warnf("ConfigMap %s has an unreadable %s annotation %q, probably from a hand edit; ignoring it", cm.Name, lastActivityAnnotation, v)
		}
		r.LastActivity = t
	}
	r.ResumeHold = cm.Annotations[resumeHoldAnnotation]
	return &r, nil
}
