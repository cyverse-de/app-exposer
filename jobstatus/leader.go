package jobstatus

import (
	"context"
	"time"

	"github.com/cyverse-de/app-exposer/common"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
)

var log = common.Log

// Lease tuning matches the controller-runtime defaults — short enough that
// failover takes ~15s, long enough to ride out brief API-server hiccups
// without thrashing.
const (
	leaseDuration = 15 * time.Second
	renewDeadline = 10 * time.Second
	retryPeriod   = 2 * time.Second
)

// leaderLoopBackoff is the pause between leader-election attempts when the
// previous attempt returned (lost leadership or failed to acquire). Keeps the
// loop from hot-spinning if the API server briefly rejects lease writes.
const leaderLoopBackoff = 5 * time.Second

// LeaseConfig names the coordination Lease that elects the one replica
// allowed to publish status updates.
type LeaseConfig struct {
	Clientset kubernetes.Interface
	Namespace string
	Name      string
	// Identity is unique per replica, e.g. the pod name.
	Identity string
}

// RunWhileLeader blocks until ctx is done, repeatedly competing for the
// Lease. Each time this replica wins it calls lead with a context that is
// cancelled when leadership is lost; lead should return once that happens.
func RunWhileLeader(ctx context.Context, cfg LeaseConfig, lead func(leaderCtx context.Context)) error {
	lock := &resourcelock.LeaseLock{
		LeaseMeta: metav1.ObjectMeta{
			Name:      cfg.Name,
			Namespace: cfg.Namespace,
		},
		Client: cfg.Clientset.CoordinationV1(),
		LockConfig: resourcelock.ResourceLockConfig{
			Identity: cfg.Identity,
		},
	}

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		leaderelection.RunOrDie(ctx, leaderelection.LeaderElectionConfig{
			Lock:            lock,
			LeaseDuration:   leaseDuration,
			RenewDeadline:   renewDeadline,
			RetryPeriod:     retryPeriod,
			ReleaseOnCancel: true,
			Name:            cfg.Name,
			Callbacks: leaderelection.LeaderCallbacks{
				OnStartedLeading: func(leaderCtx context.Context) {
					log.Infof("acquired status-publisher leadership (identity=%s)", cfg.Identity)
					lead(leaderCtx)
				},
				OnStoppedLeading: func() {
					log.Warnf("lost status-publisher leadership (identity=%s); status updates stop until it is regained", cfg.Identity)
				},
				OnNewLeader: func(identity string) {
					if identity != cfg.Identity {
						log.Infof("observed new status-publisher leader: %s", identity)
					}
				},
			},
		})

		// RunOrDie returned — either leadership was lost or ctx is done.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(leaderLoopBackoff):
		}
	}
}
