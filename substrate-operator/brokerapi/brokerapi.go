// Package brokerapi is the data broker's wire contract with the transfers
// container, kept free of the broker's dependencies.
package brokerapi

// Routes the transfers container calls.
const (
	RouteManifest = "/v1/manifest"
	RouteInputs   = "/v1/inputs"
	RouteOutputs  = "/v1/outputs"
	// PathParam names the file in input and output requests.
	PathParam = "path"
)

// Input is one file to stage.
type Input struct {
	// Path is the file in the Data Store.
	Path string `json:"path"`
	// Dest is where it goes, relative to the working directory.
	Dest string `json:"dest"`
}

// Manifest is what the transfers container moves.
type Manifest struct {
	Inputs []Input `json:"inputs"`
	// Excludes are paths, relative to the working directory, not uploaded.
	Excludes []string `json:"excludes"`
}
