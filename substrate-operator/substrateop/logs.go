package substrateop

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/cyverse-de/app-exposer/common"
	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/labstack/echo/v4"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// transfersContainerName is the v1 transfers component's container.
// substrate-operator's analyses have none, so the component has no lines.
const transfersContainerName = "transfers"

// maxLogLine bounds one worker log line; Substrate wraps each actor line in
// JSON, so this is a little more than the actor's own longest line. Longer
// lines are skipped rather than failing the request.
const maxLogLine = 1 << 20

// maxLogLines caps the lines one request returns, so a long-lived worker's
// log can't exhaust the operator's memory; it is also the tail when none is
// asked for.
const maxLogLines = 10000

// componentContainers maps the v1 log components to actor container names.
// There is no proxy component: the edge proxy runs in the operator.
var componentContainers = map[string]string{
	opapi.ComponentApp:       appContainerName,
	opapi.ComponentTransfers: transfersContainerName,
}

// workerLogLine is the part of a Substrate worker's JSON log line the
// operator reads. Every line carries the actor that emitted it, and container
// lines also carry the container.
type workerLogLine struct {
	Labels struct {
		ActorUID  string `json:"ate.actor.uid"`
		Container string `json:"ate.actor.container.name"`
	} `json:"labels"`
	Message string `json:"message"`
	Time    string `json:"time"`
}

// HandleLogs returns an analysis's recent log lines. They come from the logs
// of the worker pod running the actor, so they're available only while the
// analysis runs, and only since its latest resume.
func (o *Operator) HandleLogs(c echo.Context) error {
	q, err := parseLogQuery(c)
	if err != nil {
		return err
	}
	e, err := o.lookup(c)
	if err != nil {
		return err
	}
	assignment := e.Actor.GetStatus().GetWorkerAssignment()
	if e.Actor.GetStatus().GetState() != ateapi.ActorState_ACTOR_STATE_RUNNING || assignment.GetWorkerPod() == "" {
		return echo.NewHTTPError(http.StatusConflict, "logs are available only while the analysis is running")
	}

	ctx := c.Request().Context()
	stream, err := o.kube.CoreV1().Pods(assignment.GetWorkerNamespace()).GetLogs(assignment.GetWorkerPod(), &q.podOptions).Stream(ctx)
	if err != nil {
		log.Errorf("reading logs of worker pod %s/%s for analysis %s failed; the operator may lack RBAC on pods/log in that namespace, or the pod just went away: %v",
			assignment.GetWorkerNamespace(), assignment.GetWorkerPod(), e.Record.AnalysisID, err)
		return echo.NewHTTPError(http.StatusInternalServerError, "reading logs failed; see operator logs")
	}
	defer common.LogClose("worker log stream", stream)

	lines, err := actorLogLines(stream, e.Actor.GetMetadata().GetUid(), q.container, q.tail, q.timestamps)
	if err != nil {
		log.Errorf("reading the worker log stream for analysis %s failed partway; the worker pod probably restarted or the kubelet dropped the stream: %v", e.Record.AnalysisID, err)
		return echo.NewHTTPError(http.StatusInternalServerError, "reading logs failed; see operator logs")
	}
	return c.JSON(http.StatusOK, opapi.LogsResponse{
		SinceTime: strconv.FormatInt(time.Now().Unix(), 10),
		Lines:     lines,
	})
}

type logQuery struct {
	container  string
	tail       int
	timestamps bool
	podOptions corev1.PodLogOptions
}

// parseLogQuery reads the v1 log parameters. The time bounds go to the pod
// log request; the tail applies after filtering, since a worker's log mixes
// every actor it has run.
func parseLogQuery(c echo.Context) (*logQuery, error) {
	component := c.QueryParam(opapi.LogsComponent)
	if component == "" {
		component = opapi.ComponentApp
	}
	container, ok := componentContainers[component]
	if !ok {
		return nil, echo.NewHTTPError(http.StatusBadRequest, "unknown log component "+component)
	}
	q := &logQuery{container: container}
	if v := c.QueryParam(opapi.LogsPrevious); v != "" {
		previous, err := strconv.ParseBool(v)
		if err != nil {
			return nil, badLogParam(opapi.LogsPrevious, v, "a boolean")
		}
		if previous {
			return nil, echo.NewHTTPError(http.StatusBadRequest, "Substrate analyses keep no logs from before their latest resume")
		}
	}
	if v := c.QueryParam(opapi.LogsTimestamps); v != "" {
		var err error
		if q.timestamps, err = strconv.ParseBool(v); err != nil {
			return nil, badLogParam(opapi.LogsTimestamps, v, "a boolean")
		}
	}
	if v := c.QueryParam(opapi.LogsTailLines); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return nil, badLogParam(opapi.LogsTailLines, v, "a non-negative integer")
		}
		q.tail = n
	}
	if q.tail == 0 || q.tail > maxLogLines {
		q.tail = maxLogLines
	}
	if v := c.QueryParam(opapi.LogsSince); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			return nil, badLogParam(opapi.LogsSince, v, "a positive number of seconds")
		}
		q.podOptions.SinceSeconds = &n
	}
	if v := c.QueryParam(opapi.LogsSinceTime); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return nil, badLogParam(opapi.LogsSinceTime, v, "a Unix time in seconds")
		}
		t := metav1.Unix(n, 0)
		q.podOptions.SinceTime = &t
	}
	if q.podOptions.SinceSeconds != nil && q.podOptions.SinceTime != nil {
		return nil, echo.NewHTTPError(http.StatusBadRequest, "since and since-time can't be combined")
	}
	return q, nil
}

func badLogParam(name, value, want string) error {
	return echo.NewHTTPError(http.StatusBadRequest, fmt.Sprintf("invalid %s value %q: must be %s", name, value, want))
}

// actorLogLines picks the last tail lines of one actor container out of a
// worker pod's log. Lines that aren't JSON, are longer than maxLogLine, or come
// from other actors or from Substrate's lifecycle events are skipped. A tail
// of 0 keeps every line.
func actorLogLines(r io.Reader, actorUID, container string, tail int, timestamps bool) ([]string, error) {
	lines := []string{}
	br := bufio.NewReaderSize(r, maxLogLine)
	for {
		raw, err := br.ReadSlice('\n')
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
			if err := skipRestOfLine(br); err != nil {
				return lines, err
			}
			continue
		case err != nil && !errors.Is(err, io.EOF):
			return lines, err
		}
		var l workerLogLine
		if json.Unmarshal(raw, &l) == nil && l.Labels.ActorUID == actorUID && l.Labels.Container == container {
			line := l.Message
			if timestamps {
				line = l.Time + " " + line
			}
			lines = append(lines, line)
			if tail > 0 && len(lines) > 2*tail {
				lines = append(lines[:0], lines[len(lines)-tail:]...)
			}
		}
		if err != nil {
			break
		}
	}
	if tail > 0 && len(lines) > tail {
		lines = lines[len(lines)-tail:]
	}
	return lines, nil
}

// skipRestOfLine discards the rest of a line too long for the reader's buffer.
func skipRestOfLine(br *bufio.Reader) error {
	for {
		_, err := br.ReadSlice('\n')
		if !errors.Is(err, bufio.ErrBufferFull) {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}
