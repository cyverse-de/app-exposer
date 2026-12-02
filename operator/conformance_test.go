package operator

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/operatorapi/v1/conformance"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
)

// TestV1Conformance runs the operator API v1 contract suite against
// vice-operator backed by fake k8s clients.
func TestV1Conformance(t *testing.T) {
	op, _, _ := newTestOperator(t, 10)
	configureBuild(op)
	op.baseDomain = "cyverse.run"
	op.clusterName = "conformance"

	e := echo.New()
	op.RegisterV1Routes(e.Group(opapi.PathPrefix))

	conformance.Run(t, conformance.Harness{
		Handler: e,
		NewSpec: func(id opapi.AnalysisID) opapi.AnalysisSpec {
			spec := specTestSpec()
			spec.AnalysisID = id
			spec.ExternalID = opapi.ExternalID("ext-" + string(id))
			return spec
		},
	})
}

// TestLaunchV1SucceedsWhenDescribeFails checks that a launch whose resources
// were applied answers 201 even if describing it fails, so the scheduler
// doesn't launch the same analysis on another operator.
func TestLaunchV1SucceedsWhenDescribeFails(t *testing.T) {
	op, clientset, _ := newTestOperator(t, 10)
	configureBuild(op)
	e := echo.New()
	op.RegisterV1Routes(e.Group(opapi.PathPrefix))

	spec := specTestSpec()
	body, err := json.Marshal(spec)
	require.NoError(t, err)

	// Fail only the describe: the capacity check lists deployments too, so
	// start failing once the deployment has been created.
	var applied atomic.Bool
	clientset.PrependReactor("create", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
		applied.Store(true)
		return false, nil, nil
	})
	clientset.PrependReactor("list", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
		if !applied.Load() {
			return false, nil, nil
		}
		return true, nil, errors.New("k8s API unavailable")
	})

	req := httptest.NewRequest(http.MethodPost, opapi.PathPrefix+opapi.RouteAnalyses, bytes.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	require.True(t, applied.Load(), "the launch should have created the deployment, arming the failing describe")
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var a opapi.Analysis
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &a))
	assert.Equal(t, spec.AnalysisID, a.AnalysisID)
	assert.Equal(t, opapi.StatePending, a.State)
}
