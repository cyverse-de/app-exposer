// Package cpustats measures how much CPU each actor template uses, from the
// cumulative counters each node's atelet publishes on its Prometheus
// endpoint. substrate-operator creates one template per analysis, so a
// template's usage is its analysis's.
package cpustats

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/cyverse-de/app-exposer/common"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

var log = common.Log

const (
	cpuMetric     = "ate_actor_stats_cpu_time_seconds_total"
	atespaceLabel = "ate_template_atespace"
	templateLabel = "ate_template_name"
	// scrapeTimeout bounds one atelet's metrics request.
	scrapeTimeout = 10 * time.Second
)

// Usage reports the CPU an actor template has used.
type Usage interface {
	// Cores is the template's average CPU use, in cores, over at least the
	// configured window, measured only from samples taken after since. It
	// reports false when there aren't enough samples to say.
	Cores(atespace, template string, since time.Time) (float64, bool)
}

// Config locates the atelets and paces the sampling.
type Config struct {
	// Namespace and Selector find the atelet pods, e.g. "ate-system" and
	// "app=atelet".
	Namespace string
	Selector  string
	// Port is atelet's metrics port.
	Port int
	// Interval is how often to scrape. atelet itself samples actors once a
	// minute by default, so scraping much faster gains nothing.
	Interval time.Duration
	// Window is the shortest span a rate is taken over. It must cover at
	// least two of atelet's samples, or an unchanged counter can't be told
	// apart from an idle actor.
	Window time.Duration
}

type key struct{ atespace, template string }

type sample struct {
	at      time.Time
	seconds float64
}

// Sampler scrapes atelets and keeps recent counter samples per template.
type Sampler struct {
	kube   kubernetes.Interface
	cfg    Config
	client *http.Client

	mu      sync.Mutex
	history map[key][]sample
	// seenOn is the templates each atelet pod reported when last read.
	seenOn map[string][]key
}

// NewSampler returns a Sampler for cfg.
func NewSampler(kube kubernetes.Interface, cfg Config) (*Sampler, error) {
	if cfg.Interval <= 0 || cfg.Window < 2*cfg.Interval {
		return nil, errors.New("the CPU sampling interval must be positive and the window at least twice it")
	}
	return &Sampler{kube: kube, cfg: cfg, client: &http.Client{Timeout: scrapeTimeout}, history: map[key][]sample{}, seenOn: map[string][]key{}}, nil
}

// Run scrapes every Interval while leading reports true, until ctx is done.
// Followers don't scrape, and forget what they had, since only the leader
// suspends and stale samples would span its time as a follower.
func (s *Sampler) Run(ctx context.Context, leading func() bool) {
	t := time.NewTicker(s.cfg.Interval)
	defer t.Stop()
	for {
		if leading() {
			if err := s.Scrape(ctx); err != nil && ctx.Err() == nil {
				log.Errorf("measuring analysis CPU failed in part, so analyses the unreadable atelets last reported stay running even if idle; atelet may be down or its metrics port unreachable from the operator: %v", err)
			}
		} else {
			s.forget()
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Sampler) forget() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.history)
	clear(s.seenOn)
}

// Scrape reads every atelet and records one sample per template, and returns
// the atelets it couldn't read. A template an unreadable atelet last reported
// loses its samples, since the rest of its total could stay flat while its
// actor runs there, so Cores can't call it idle until its history rebuilds.
func (s *Sampler) Scrape(ctx context.Context) error {
	pods, err := s.kube.CoreV1().Pods(s.cfg.Namespace).List(ctx, metav1.ListOptions{LabelSelector: s.cfg.Selector})
	if err != nil {
		return fmt.Errorf("listing atelet pods: %w", err)
	}
	totals := map[key]float64{}
	errs := make([]error, 0, len(pods.Items))
	seenOn := make(map[string][]key, len(pods.Items))
	var unreadable []string
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.Status.Phase != corev1.PodRunning || p.Status.PodIP == "" {
			errs = append(errs, fmt.Errorf("atelet pod %s is not running", p.Name))
			unreadable = append(unreadable, p.Name)
			continue
		}
		keys, err := s.scrapeOne(ctx, p.Status.PodIP, totals)
		if err != nil {
			errs = append(errs, fmt.Errorf("scraping atelet pod %s: %w", p.Name, err))
			unreadable = append(unreadable, p.Name)
			continue
		}
		seenOn[p.Name] = keys
	}

	s.mu.Lock()
	for _, name := range unreadable {
		// Kept, so the templates stay unmeasured until the atelet is read.
		seenOn[name] = s.seenOn[name]
		for _, k := range s.seenOn[name] {
			delete(totals, k)
		}
	}
	s.seenOn = seenOn
	s.mu.Unlock()

	s.record(time.Now(), totals)
	return errors.Join(errs...)
}

// scrapeOne adds one atelet's counters to totals and returns their templates.
func (s *Sampler) scrapeOne(ctx context.Context, ip string, totals map[key]float64) ([]key, error) {
	url := "http://" + net.JoinHostPort(ip, strconv.Itoa(s.cfg.Port)) + "/metrics"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer common.CloseBody(resp)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s answered %s", url, resp.Status)
	}
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("parsing %s: %w", url, err)
	}
	metrics := families[cpuMetric].GetMetric()
	keys := make([]key, 0, len(metrics))
	for _, m := range metrics {
		var k key
		for _, l := range m.GetLabel() {
			switch l.GetName() {
			case atespaceLabel:
				k.atespace = l.GetValue()
			case templateLabel:
				k.template = l.GetValue()
			}
		}
		totals[k] += m.GetCounter().GetValue()
		keys = append(keys, k)
	}
	return keys, nil
}

// record adds a sample per template, and drops samples too old to matter and
// templates no atelet reports any more.
func (s *Sampler) record(at time.Time, totals map[key]float64) {
	keep := at.Add(-(s.cfg.Window + 2*s.cfg.Interval))
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.history {
		if _, ok := totals[k]; !ok {
			delete(s.history, k)
		}
	}
	for k, v := range totals {
		h := s.history[k]
		for len(h) > 0 && h[0].at.Before(keep) {
			h = h[1:]
		}
		s.history[k] = append(h, sample{at: at, seconds: v})
	}
}

// Cores implements Usage.
func (s *Sampler) Cores(atespace, template string, since time.Time) (float64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.history[key{atespace, template}]
	if len(h) < 2 {
		return 0, false
	}
	last := h[len(h)-1]
	for i := len(h) - 2; i >= 0; i-- {
		first := h[i]
		if first.at.Before(since) {
			break
		}
		if last.at.Sub(first.at) < s.cfg.Window {
			continue
		}
		// A lower counter means an atelet restarted and lost its total.
		if last.seconds < first.seconds {
			return 0, false
		}
		return (last.seconds - first.seconds) / last.at.Sub(first.at).Seconds(), true
	}
	return 0, false
}
