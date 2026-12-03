package vicepages

import (
	"strings"
	"testing"
)

func TestLoadingPageHTML(t *testing.T) {
	tests := []struct {
		name     string
		resuming bool
		want     []string
		notWant  string
	}{
		{"first launch", false, []string{"<title>Launching: JupyterLab", "Launching <span", `var action = "Launch"`}, "Resuming"},
		{"resume", true, []string{"<title>Resuming: JupyterLab", "Resuming <span", `var action = "Resume"`}, "Launching"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			html, err := LoadingPageHTML(LoadingPage{AppName: "JupyterLab", AnalysisID: "a1", Resuming: tt.resuming})
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range tt.want {
				if !strings.Contains(html, w) {
					t.Errorf("page lacks %q", w)
				}
			}
			if strings.Contains(html, tt.notWant) {
				t.Errorf("page contains %q", tt.notWant)
			}
		})
	}
}
