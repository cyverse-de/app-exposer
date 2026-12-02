package incluster

import (
	"testing"

	"github.com/cyverse-de/app-exposer/constants"
	"github.com/cyverse-de/model/v10"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// baseInit returns a fully-populated Init for use in tests. Individual test
// cases override only the fields relevant to the scenario under test.
func baseInit() *Init {
	return &Init{
		PorklockImage:                 "harbor.cyverse.org/de/porklock",
		PorklockTag:                   "latest",
		UseCSIDriver:                  true,
		InputPathListIdentifier:       "imapathlist",
		TicketInputPathListIdentifier: "imaticketpathlist",
		ImagePullSecretName:           "imanimagepullsecret",
		ViceProxyImage:                "harbor.cyverse.org/de/vice-proxy",
		FrontendBaseURL:               "https://de.example.org",
		ViceDomain:                    "cyverse.run",
		VICEBackendNamespace:          "prod",
		AppsServiceBaseURL:            "http://apps.prod",
		ViceNamespace:                 "vice-apps",
		JobStatusURL:                  "http://job-status-recorder.prod",
		UserSuffix:                    "@example.org",
		PermissionsURL:                "http://permissions.prod",
		IRODSZone:                     "example",
		GatewayProvider:               "traefik",
	}
}

func TestMillicoresFromRequirements(t *testing.T) {
	tests := []struct {
		name    string
		req     apiv1.ResourceRequirements
		want    string
		wantErr string
	}{
		{
			name: "whole CPUs",
			req:  apiv1.ResourceRequirements{Limits: apiv1.ResourceList{apiv1.ResourceCPU: resource.MustParse("2")}},
			want: "2000",
		},
		{
			name: "fractional CPUs",
			req:  apiv1.ResourceRequirements{Limits: apiv1.ResourceList{apiv1.ResourceCPU: resource.MustParse("500m")}},
			want: "500",
		},
		{
			name:    "no CPU limit",
			req:     apiv1.ResourceRequirements{Limits: apiv1.ResourceList{apiv1.ResourceMemory: resource.MustParse("1Gi")}},
			wantErr: "no CPU limit",
		},
		{
			name:    "nil Limits map",
			req:     apiv1.ResourceRequirements{},
			wantErr: "no CPU limit",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := MillicoresFromRequirements(&tt.req)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Nil(t, result)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, result.String())
		})
	}
}

func TestViceProxyCommand(t *testing.T) {
	cfg := baseInit()
	i := New(cfg, nil, nil, nil, nil)
	command := i.viceProxyCommand()

	// The command should just be the binary name with no args.
	assert.Equal(t, []string{"vice-proxy"}, command)
}

// The vice-proxy readiness probe must hit /url-ready rather than "/", which
// redirects unauthenticated requests to Keycloak and spams ProbeWarning events.
func TestViceProxyReadinessProbePath(t *testing.T) {
	i := New(baseInit(), nil, nil, nil, nil)
	job := &model.Job{Steps: make([]model.Step, 1)}
	job.Steps[0].Component.Container.Ports = []model.Ports{{ContainerPort: 7681}}

	containers := i.deploymentContainers(job)

	var proxy *apiv1.Container
	for idx := range containers {
		if containers[idx].Name == constants.VICEProxyContainerName {
			proxy = &containers[idx]
			break
		}
	}
	require.NotNil(t, proxy, "vice-proxy container not found")
	require.NotNil(t, proxy.ReadinessProbe)
	require.NotNil(t, proxy.ReadinessProbe.HTTPGet)
	assert.Equal(t, "/url-ready", proxy.ReadinessProbe.HTTPGet.Path)
	assert.Equal(t, int(constants.VICEProxyPort), proxy.ReadinessProbe.HTTPGet.Port.IntValue())
}
