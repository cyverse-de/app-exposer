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
	// Data bounds what the analysis's transfers may read and write.
	Data Data `json:"data"`

	// LastActivity is the latest user traffic any replica has recorded for
	// the analysis; zero if none yet.
	LastActivity time.Time `json:"-"`
}

// Data is the part of the Data Store an analysis may use, all paths
// absolute in the Data Store.
type Data struct {
	// Inputs are the files to stage, and folders, which end in "/".
	Inputs []string `json:"inputs,omitempty"`
	// OutputDir receives the working directory's files on upload.
	OutputDir string `json:"outputDir"`
	// Excludes are paths, relative to the working directory, not uploaded.
	Excludes []string `json:"excludes,omitempty"`
	// FileMetadata is applied to every uploaded file.
	FileMetadata []opapi.MetadataAVU `json:"fileMetadata,omitempty"`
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
	if !r.LastActivity.IsZero() {
		cm.Annotations = map[string]string{lastActivityAnnotation: r.LastActivity.UTC().Format(time.RFC3339)}
	}
	return cm, nil
}

// Put creates or replaces the record for r.AnalysisID.
func (s *ConfigMaps) Put(ctx context.Context, r *Record) error {
	cm, err := s.configMap(r)
	if err != nil {
		return err
	}
	cms := s.client.CoreV1().ConfigMaps(s.namespace)
	_, err = cms.Create(ctx, cm, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		_, err = cms.Update(ctx, cm, metav1.UpdateOptions{})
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
		return err
	}
	_, err = s.client.CoreV1().ConfigMaps(s.namespace).Patch(ctx, configMapName(id), types.MergePatchType, patch, metav1.PatchOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("recording activity for analysis %s: %w", id, err)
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
	return &r, nil
}
