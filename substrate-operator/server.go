package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/cyverse-de/app-exposer/substrate-operator/state"
	"github.com/labstack/echo/v4"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	// shutdownTimeout bounds how long in-flight API requests get on shutdown.
	shutdownTimeout = 10 * time.Second
	// readHeaderTimeout keeps slow clients from holding connections open.
	readHeaderTimeout = 30 * time.Second
)

// serve runs e on port until ctx is done, then gives in-flight requests
// shutdownTimeout to finish.
func serve(ctx context.Context, name string, e *echo.Echo, port int) error {
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := e.Shutdown(shutdownCtx); err != nil {
			log.Errorf("shutting down the %s listener: %v", name, err)
		}
	}()
	// Long-lived connections such as WebSockets rule out read and write
	// timeouts, but a client still has to send its headers promptly.
	e.Server.ReadHeaderTimeout = readHeaderTimeout
	if err := e.Start(fmt.Sprintf(":%d", port)); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("%s listener: %w", name, err)
	}
	return nil
}

// firstPoll blocks until a poll succeeds, so the API never serves an empty
// cache and a misconfiguration shows up in the logs before traffic arrives.
func firstPoll(ctx context.Context, p *state.Poller, retryInterval time.Duration) error {
	for {
		err := p.Poll(ctx)
		if err == nil {
			return nil
		}
		log.Errorf("the first poll of analysis state failed; the API starts once one succeeds: %v", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(retryInterval):
		}
	}
}

func kubeClient(kubeconfig string) (kubernetes.Interface, error) {
	var (
		rc  *rest.Config
		err error
	)
	if kubeconfig == "" {
		rc, err = rest.InClusterConfig()
	} else {
		rc, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
	}
	if err != nil {
		return nil, fmt.Errorf("loading Kubernetes config: %w", err)
	}
	return kubernetes.NewForConfig(rc)
}

// parseSelector parses "k=v,k2=v2".
func parseSelector(s string) (map[string]string, error) {
	sel := map[string]string{}
	for pair := range strings.SplitSeq(s, ",") {
		if pair == "" {
			continue
		}
		k, v, ok := strings.Cut(pair, "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("--worker-selector entry %q is not key=value", pair)
		}
		sel[k] = v
	}
	if len(sel) == 0 {
		return nil, fmt.Errorf("--worker-selector must name at least one label, or analyses could land on any pool")
	}
	return sel, nil
}
