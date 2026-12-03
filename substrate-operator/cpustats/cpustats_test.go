package cpustats

import (
	"fmt"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

var testCfg = Config{Namespace: "ate-system", Selector: "app=atelet", Interval: 30 * time.Second, Window: 2 * time.Minute}

func TestCores(t *testing.T) {
	t0 := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	// series returns one sample every 30 seconds, using perMinute CPU seconds
	// a minute, the way atelet's once-a-minute counter looks to a 30-second
	// scrape: it moves every other sample.
	series := func(n int, perMinute float64) []float64 {
		v := make([]float64, n)
		for i := range v {
			v[i] = 100 + perMinute*float64(i/2)
		}
		return v
	}
	tests := []struct {
		name      string
		values    []float64
		since     time.Time
		wantCores float64
		wantOK    bool
	}{
		{"idle", series(6, 0), t0, 0, true},
		{"one busy core", series(6, 60), t0, 1, true},
		{"fewer samples than the window", series(4, 60), t0, 0, false},
		{"resumed too recently to measure", series(6, 0), t0.Add(time.Minute), 0, false},
		{"atelet restarted", []float64{100, 100, 100, 100, 100, 5}, t0, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := NewSampler(fake.NewClientset(), testCfg)
			if err != nil {
				t.Fatal(err)
			}
			for i, v := range tt.values {
				s.record(t0.Add(time.Duration(i)*testCfg.Interval), map[key]float64{{"space", "t1"}: v})
			}
			cores, ok := s.Cores("space", "t1", tt.since)
			if ok != tt.wantOK || math.Abs(cores-tt.wantCores) > 0.2 {
				t.Errorf("Cores = %.3f, %v; want about %.3f, %v", cores, ok, tt.wantCores, tt.wantOK)
			}
		})
	}
}

// atelet serves a metrics page with one CPU counter.
func atelet(t *testing.T, template string, seconds float64) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, "# TYPE %s counter\n%s{ate_template_atespace=\"space\",ate_template_name=%q,ate_sandbox_class=\"gvisor\"} %g\n", cpuMetric, cpuMetric, template, seconds)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func ateletPod(name string, srv *httptest.Server) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ate-system", Labels: map[string]string{"app": "atelet"}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "127.0.0.1"},
	}
}

func TestScrape(t *testing.T) {
	// Both "nodes" listen on 127.0.0.1; the port is per sampler, so each
	// sampler scrapes one server, and a second pod points at the same one.
	srv := atelet(t, "t1", 42)
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	cfg := testCfg
	cfg.Port, _ = strconv.Atoi(port)

	kube := fake.NewClientset(ateletPod("atelet-a", srv), ateletPod("atelet-b", srv))
	s, err := NewSampler(kube, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Scrape(t.Context()); err != nil {
		t.Fatal(err)
	}
	if h := s.history[key{"space", "t1"}]; len(h) != 1 || h[0].seconds != 84 {
		t.Errorf("history = %+v, want one sample summing both atelets to 84", h)
	}

	// An atelet that can't be read fails the scrape, which still records what
	// the others report.
	down := ateletPod("atelet-c", srv)
	down.Status.PodIP = "127.0.0.2"
	if _, err := kube.CoreV1().Pods("ate-system").Create(t.Context(), down, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := s.Scrape(t.Context()); err == nil {
		t.Error("a scrape missing an atelet succeeded")
	}
	if h := s.history[key{"space", "t1"}]; len(h) != 2 || h[1].seconds != 84 {
		t.Errorf("history = %+v, want a second sample of 84 from the readable atelets", h)
	}

	// An atelet that reported a template and can't be read now may be where
	// its actor runs, so the template goes unmeasured until it's read again.
	b, err := kube.CoreV1().Pods("ate-system").Get(t.Context(), "atelet-b", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	b.Status.PodIP = "127.0.0.2"
	if _, err := kube.CoreV1().Pods("ate-system").Update(t.Context(), b, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.Scrape(t.Context()); err == nil {
			t.Error("a scrape missing an atelet succeeded")
		}
		if h := s.history[key{"space", "t1"}]; len(h) != 0 {
			t.Errorf("history = %+v, want none while an atelet that reported t1 is unreadable", h)
		}
	}
	b.Status.PodIP = "127.0.0.1"
	if _, err := kube.CoreV1().Pods("ate-system").Update(t.Context(), b, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := s.Scrape(t.Context()); err == nil {
		t.Error("a scrape missing an atelet succeeded")
	}
	if h := s.history[key{"space", "t1"}]; len(h) != 1 || h[0].seconds != 84 {
		t.Errorf("history = %+v, want sampling to restart once the atelet is read", h)
	}
}

func TestNewSamplerChecksWindow(t *testing.T) {
	if _, err := NewSampler(fake.NewClientset(), Config{Interval: time.Minute, Window: time.Minute}); err == nil {
		t.Error("NewSampler accepted a window shorter than two intervals")
	}
}
