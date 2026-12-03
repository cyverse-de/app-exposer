package substrateop

import (
	"testing"

	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/substrate-operator/images"
)

func TestWorkingDir(t *testing.T) {
	tests := []struct {
		name     string
		specDir  string
		imageDir string
		want     string
	}{
		{"image's WORKDIR", "", "/home/jovyan", "/home/jovyan"},
		{"spec's directory wins", "/home/rstudio", "/home/jovyan", "/home/rstudio"},
		{"neither names one", "", "", defaultWorkingDir},
		{"an image WORKDIR of / is ignored", "", "/", defaultWorkingDir},
		{"a spec directory of / is ignored", "/", "/home/jovyan", "/home/jovyan"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := &opapi.AnalysisSpec{Container: opapi.ContainerSpec{WorkingDir: tt.specDir}}
			if got := workingDir(spec, images.Image{WorkingDir: tt.imageDir}); got != tt.want {
				t.Errorf("workingDir = %q, want %q", got, tt.want)
			}
		})
	}
}
