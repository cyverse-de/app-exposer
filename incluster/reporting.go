package incluster

import (
	"github.com/cyverse-de/app-exposer/common"
	"github.com/cyverse-de/app-exposer/reporting"
)

// Type aliases for backward compatibility — canonical types live in reporting/.
type MetaInfo = reporting.MetaInfo
type DeploymentInfo = reporting.DeploymentInfo
type PodInfo = reporting.PodInfo
type ConfigMapInfo = reporting.ConfigMapInfo
type ServiceInfoPort = reporting.ServiceInfoPort
type ServiceInfo = reporting.ServiceInfo
type IngressInfo = reporting.IngressInfo
type RouteInfo = reporting.RouteInfo

// ResourceInfo contains all of the K8s resource information about a running
// VICE analysis that we know of and care about.
type ResourceInfo struct {
	Deployments []DeploymentInfo `json:"deployments"`
	Pods        []PodInfo        `json:"pods"`
	ConfigMaps  []ConfigMapInfo  `json:"configMaps"`
	Services    []ServiceInfo    `json:"services"`
	Routes      []RouteInfo      `json:"routes"`
}

// FixUsername normalizes a username by appending the configured user suffix
// if it is not already present.
func (i *Incluster) FixUsername(username string) string {
	return common.FixUsername(username, i.UserSuffix)
}
