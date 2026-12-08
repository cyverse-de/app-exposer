package incluster

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/cockroachdb/apd"
	"github.com/cyverse-de/app-exposer/apps"
	"github.com/cyverse-de/app-exposer/common"
	"github.com/cyverse-de/app-exposer/constants"
	"github.com/cyverse-de/app-exposer/db"
	"github.com/cyverse-de/app-exposer/incluster/jobinfo"
	"github.com/cyverse-de/app-exposer/operatorclient"
	"github.com/cyverse-de/app-exposer/quota"

	"github.com/jmoiron/sqlx"
	"github.com/pkg/errors"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/cyverse-de/model/v10"
	apiv1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	gatewayclient "sigs.k8s.io/gateway-api/pkg/client/clientset/versioned/typed/apis/v1"
)

var log = common.Log

// httpClientTimeout bounds calls to the apps service and job-status-listener.
const httpClientTimeout = 30 * time.Second

var httpClient = http.Client{Transport: otelhttp.NewTransport(http.DefaultTransport), Timeout: httpClientTimeout}

// Init contains configuration for configuring an *Incluster.
type Init struct {
	PorklockImage                 string
	PorklockTag                   string
	UseCSIDriver                  bool
	InputPathListIdentifier       string
	TicketInputPathListIdentifier string
	ImagePullSecretName           string
	ViceProxyImage                string
	FrontendBaseURL               string
	ViceDomain                    string
	VICEBackendNamespace          string
	AppsServiceBaseURL            string
	ViceNamespace                 string
	JobStatusURL                  string
	UserSuffix                    string
	PermissionsURL                string
	IRODSZone                     string
	GatewayProvider               string
	ClusterConfigSecretName       string
	SubscriptionsURL              *url.URL
	BypassUsers                   []string
	TimeLimitExtensionSeconds     int64
}

// Incluster contains information and operations for launching VICE apps inside the
// local k8s cluster.
type Incluster struct {
	Init
	clientset       kubernetes.Interface
	gatewayClient   *gatewayclient.GatewayV1Client
	db              *sqlx.DB
	statusPublisher AnalysisStatusPublisher
	apps            *apps.Apps
	quotaEnforcer   *quota.Enforcer
	jobInfo         jobinfo.JobInfo
}

// New creates a new *Incluster.
func New(init *Init, db *sqlx.DB, clientset kubernetes.Interface, gatewayClient *gatewayclient.GatewayV1Client, apps *apps.Apps) *Incluster {
	return &Incluster{
		Init:          *init,
		db:            db,
		clientset:     clientset,
		gatewayClient: gatewayClient,
		statusPublisher: &JSLPublisher{
			statusURL: init.JobStatusURL,
		},
		apps:          apps,
		quotaEnforcer: quota.NewEnforcer(clientset, db, apps, init.SubscriptionsURL, init.UserSuffix),
		jobInfo:       jobinfo.NewJobInfo(apps),
	}
}

// SetScheduler configures the operator scheduler for multi-cluster operations.
func (i *Incluster) SetScheduler(s *operatorclient.Scheduler) {
	i.quotaEnforcer.SetScheduler(s)
}

// MillicoresFromRequirements converts the CPU limit in an analysis
// container's resource requirements to millicores.
func MillicoresFromRequirements(req *apiv1.ResourceRequirements) (*apd.Decimal, error) {
	cpuQty, ok := req.Limits[apiv1.ResourceCPU]
	if !ok {
		return nil, errors.New("analysis container has no CPU limit set")
	}

	millicores := apd.New(cpuQty.MilliValue(), 0)
	log.Debugf("%s millicores reservation found", millicores.String())
	return millicores, nil
}

// Both statements return planned_end_date as stored rather than converting it to
// an epoch in SQL. The column is naive and holds wall-clock time in the
// deployment's zone, so any conversion has to name that zone; doing it with
// current_setting('TimeZone') used the database session's zone instead and
// returned an epoch off by the difference between the two — seven hours on a US
// deployment against a UTC database. plannedEndEpoch converts it correctly.

// updateTimeLimitSQL extends from the later of the current limit and now
// ($4), so extending an analysis that was suspended at its limit long ago
// leaves it with time to run rather than a limit still in the past. A NULL
// limit stays NULL (GREATEST would otherwise skip it and invent one), and the
// old limit is returned too. While a suspension pauses the limit, the extension
// goes to the time left instead, and the planned end date is moved when the
// analysis resumes. $4 is cast with ::timestamp for the reason given in
// db/timestamps.go.
const updateTimeLimitSQL = `
	UPDATE ONLY jobs
	   SET planned_end_date = CASE
	           WHEN old_value.planned_end_date IS NULL THEN NULL
	           WHEN old_value.time_limit_remaining IS NOT NULL THEN old_value.planned_end_date
	           ELSE GREATEST(old_value.planned_end_date, $4::timestamp) + interval '1 second' * $3
	       END,
	       time_limit_remaining = old_value.time_limit_remaining + interval '1 second' * $3
	  FROM (SELECT planned_end_date, time_limit_remaining FROM jobs WHERE id = $2) AS old_value
	 WHERE jobs.id = $2
	   AND jobs.user_id = $1
 RETURNING jobs.planned_end_date, old_value.planned_end_date, EXTRACT(EPOCH FROM jobs.time_limit_remaining)
`

const getTimeLimitSQL = `
	SELECT planned_end_date, EXTRACT(EPOCH FROM time_limit_remaining)
	  FROM jobs
	 WHERE jobs.id = $2
	   AND jobs.user_id = $1
`

const getUserIDSQL = `
	SELECT users.id
	  FROM users
	 WHERE username = $1
`

// TimeLimit holds the epoch timestamp (as a string) for when a VICE analysis
// will reach its planned end date. While a suspension pauses the time limit,
// Paused is set and RemainingSeconds holds the time left; the planned end date
// moves out by the time spent suspended when the analysis resumes.
type TimeLimit struct {
	TimeLimit        string `json:"time_limit"`
	Paused           bool   `json:"paused"`
	RemainingSeconds *int64 `json:"remaining_seconds,omitempty"`
}

// setRemaining records the paused time left, when there is any.
func (t *TimeLimit) setRemaining(remaining sql.NullFloat64) {
	if !remaining.Valid {
		return
	}
	seconds := int64(math.Round(remaining.Float64))
	t.Paused = true
	t.RemainingSeconds = &seconds
}

// plannedEndEpoch converts a planned end date read from the naive jobs column
// into a Unix epoch, reporting false when the column is NULL. The relabeling is
// shared with the expiration worker so the two cannot disagree about what these
// timestamps mean — see db/timestamps.go.
//
// Rounded rather than truncated because the column carries fractional seconds
// and the EXTRACT(EPOCH ...)::bigint this replaced rounded them. The zone was the
// bug; the second this API reports should not move with the fix.
func plannedEndEpoch(plannedEnd sql.NullTime) (int64, bool) {
	if !plannedEnd.Valid {
		return 0, false
	}
	return db.InLocalZone(&plannedEnd.Time).Round(time.Second).Unix(), true
}

// GetTimeLimit returns the planned end date (as a Unix epoch string) for the
// analysis with the given ID, run by the given user.
func (i *Incluster) GetTimeLimit(ctx context.Context, userID string, id constants.AnalysisID) (*TimeLimit, error) {
	var err error

	var (
		plannedEnd sql.NullTime
		remaining  sql.NullFloat64
	)
	if err = i.db.QueryRowContext(ctx, getTimeLimitSQL, userID, id).Scan(&plannedEnd, &remaining); err != nil {
		return nil, errors.Wrapf(err, "error retrieving time limit for user %s on analysis %s", userID, id)
	}

	retval := &TimeLimit{}
	if epoch, ok := plannedEndEpoch(plannedEnd); ok {
		retval.TimeLimit = fmt.Sprintf("%d", epoch)
	} else {
		retval.TimeLimit = "null"
	}
	retval.setRemaining(remaining)

	return retval, nil
}

// UpdateTimeLimit extends the planned end date for the given analysis by the
// configured time limit extension duration and returns the new epoch value. It
// also reports whether the analysis had already passed its old limit.
func (i *Incluster) UpdateTimeLimit(ctx context.Context, user string, id constants.AnalysisID) (*TimeLimit, bool, error) {
	var (
		err    error
		userID string
	)

	if !strings.HasSuffix(user, i.UserSuffix) {
		user = fmt.Sprintf("%s%s", user, i.UserSuffix)
	}

	if err = i.db.QueryRowContext(ctx, getUserIDSQL, user).Scan(&userID); err != nil {
		return nil, false, errors.Wrapf(err, "error looking user ID for %s", user)
	}

	var (
		plannedEnd, oldPlannedEnd sql.NullTime
		remaining                 sql.NullFloat64
	)
	now := time.Now()
	if err = i.db.QueryRowContext(ctx, updateTimeLimitSQL, userID, id, i.TimeLimitExtensionSeconds, now).Scan(&plannedEnd, &oldPlannedEnd, &remaining); err != nil {
		return nil, false, errors.Wrapf(err, "error extending time limit for user %s on analysis %s", userID, id)
	}

	retval := &TimeLimit{}
	epoch, ok := plannedEndEpoch(plannedEnd)
	if !ok {
		return nil, false, fmt.Errorf("analysis %s has no time limit to extend; its planned end date is set at launch and may not have been recorded yet", id)
	}
	retval.TimeLimit = fmt.Sprintf("%d", epoch)
	retval.setRemaining(remaining)

	// A paused limit had time left, whatever its stale planned end date says.
	wasExpired := !retval.Paused && oldPlannedEnd.Valid && db.InLocalZone(&oldPlannedEnd.Time).Before(now)
	return retval, wasExpired, nil
}

// isUserInBypassWhitelist checks if the given username is in the resource tracking bypass whitelist.
func (i *Incluster) isUserInBypassWhitelist(username string) bool {
	normalizedUser := common.FixUsername(username, i.UserSuffix)
	return slices.Contains(i.BypassUsers, normalizedUser)
}

// ValidateJob checks that the analysis does not exceed quota limits,
// bypassing the check for users in the configured bypass whitelist.
// Returns an HTTP status code and error when validation fails.
// gpusRequested scopes gpu.hours enforcement to GPU-requesting jobs.
func (i *Incluster) ValidateJob(ctx context.Context, job *model.Job, gpusRequested int64) (int, error) {
	if i.isUserInBypassWhitelist(job.Submitter) {
		log.Infof("Resource tracking disabled for user %s (in bypass whitelist), skipping validation for job %s", job.Submitter, job.InvocationID)
		return http.StatusOK, nil
	}
	log.Infof("Resource tracking enabled for user %s, validating job %s", job.Submitter, job.InvocationID)
	return i.quotaEnforcer.ValidateJob(ctx, job, i.ViceNamespace, gpusRequested)
}
