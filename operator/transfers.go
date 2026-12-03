package operator

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/cyverse-de/app-exposer/common"
	"github.com/cyverse-de/app-exposer/constants"
	"github.com/cyverse-de/app-exposer/filetransfer"
	"github.com/labstack/echo/v4"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// maxTransferLifetime caps how long any single save/download/upload
// goroutine may live — if the sidecar stops responding the goroutine is
// terminated deterministically instead of lingering for the pod's remaining
// lifetime.
const maxTransferLifetime = time.Hour

// transferHTTPClient is used for requests to the file-transfer sidecar.
// It has a per-request timeout to prevent goroutines from blocking forever
// if the sidecar hangs or the connection stalls. Exposed as a package var
// so tests can substitute a client whose Transport redirects to an
// httptest.Server.
var transferHTTPClient = &http.Client{Timeout: 30 * time.Second}

// pollSleep is the function triggerFileTransfer uses between polls.
// Exposed as a package-level variable so tests can replace it with a
// no-op that still observes context cancellation — this avoids waiting
// out the real initialPollInterval (5s) every time the poll loop runs.
var pollSleep = common.SleepCtx

// HandleSaveAndExit triggers the file transfer sidecar to upload outputs,
// then deletes all analysis resources. A request for an analysis whose
// save-and-exit is already running is accepted and dropped rather than started
// a second time — see saveAndExitInFlight.
//
//	@Summary		Save outputs and exit
//	@Description	Triggers the file-transfer sidecar to upload output files,
//	@Description	then deletes all K8s resources for the analysis. Runs asynchronously.
//	@Tags			transfers
//	@Param			analysis-id	path	string	true	"The analysis ID"
//	@Success		202
//	@Failure		400	{object}	common.ErrorResponse
//	@Router			/analyses/{analysis-id}/save-and-exit [post]
func (o *Operator) HandleSaveAndExit(c echo.Context) error {
	analysisID, err := requiredParam(c, constants.AnalysisIDLabel)
	if err != nil {
		return err
	}

	log.Infof("save-and-exit requested for analysis %s", analysisID)

	if _, running := o.saveAndExitInFlight.LoadOrStore(analysisID, struct{}{}); running {
		log.Infof("save-and-exit is already running for analysis %s; ignoring the duplicate request", analysisID)
		return c.NoContent(http.StatusAccepted)
	}

	// Run transfer + cleanup asynchronously with a detached, lifetime-bounded
	// context so the caller doesn't block and a stuck sidecar can't leak the
	// goroutine.
	//
	// TODO: surface upload failures back to analysis status — once the 200
	// response is sent, the user has no visibility into a failed transfer
	// today beyond the log line below.
	go func() {
		// Released even on failure, so a save-and-exit that could not finish is
		// retried by the next request rather than blocked forever.
		defer o.saveAndExitInFlight.Delete(analysisID)

		bgCtx, cancel := context.WithTimeout(context.Background(), maxTransferLifetime)
		defer cancel()

		if err := o.triggerFileTransfer(bgCtx, analysisID, filetransfer.RouteUpload); err != nil {
			log.Errorf("upload failed for analysis %s, proceeding with resource cleanup anyway: %v", analysisID, err)
		} else {
			log.Infof("upload complete for analysis %s, proceeding with cleanup", analysisID)
		}

		if err := o.deleteAnalysisResources(bgCtx, analysisID); err != nil {
			log.Errorf("cleanup failed for analysis %s: %v", analysisID, err)
		} else {
			log.Infof("cleanup complete for analysis %s", analysisID)
		}
	}()

	return c.NoContent(http.StatusAccepted)
}

// HandleDownloadInputFiles triggers the file-transfer sidecar to download
// input files for an analysis.
//
//	@Summary		Download input files
//	@Description	Triggers the file-transfer sidecar to download input files
//	@Description	for the analysis. Runs asynchronously.
//	@Tags			transfers
//	@Param			analysis-id	path	string	true	"The analysis ID"
//	@Success		202
//	@Failure		400	{object}	common.ErrorResponse
//	@Router			/analyses/{analysis-id}/download-input-files [post]
func (o *Operator) HandleDownloadInputFiles(c echo.Context) error {
	return o.handleAsyncTransfer(c, "download-input-files", filetransfer.RouteDownload)
}

// HandleSaveOutputFiles triggers the file-transfer sidecar to upload
// output files for an analysis.
//
//	@Summary		Save output files
//	@Description	Triggers the file-transfer sidecar to upload output files
//	@Description	for the analysis. Runs asynchronously.
//	@Tags			transfers
//	@Param			analysis-id	path	string	true	"The analysis ID"
//	@Success		202
//	@Failure		400	{object}	common.ErrorResponse
//	@Router			/analyses/{analysis-id}/save-output-files [post]
func (o *Operator) HandleSaveOutputFiles(c echo.Context) error {
	return o.handleAsyncTransfer(c, "save-output-files", filetransfer.RouteUpload)
}

// handleAsyncTransfer validates the analysis-id param, starts a file
// transfer in a background goroutine, and returns 202 Accepted immediately.
// The caller (user) does not block on the transfer.
func (o *Operator) handleAsyncTransfer(c echo.Context, action, transferPath string) error {
	analysisID, err := requiredParam(c, constants.AnalysisIDLabel)
	if err != nil {
		return err
	}

	log.Infof("%s requested for analysis %s", action, analysisID)

	// Detached, lifetime-bounded context (see HandleSaveAndExit).
	go func() {
		bgCtx, cancel := context.WithTimeout(context.Background(), maxTransferLifetime)
		defer cancel()

		if err := o.triggerFileTransfer(bgCtx, analysisID, transferPath); err != nil {
			log.Errorf("%s failed for %s: %v", action, analysisID, err)
		} else {
			log.Infof("%s succeeded for analysis %s", action, analysisID)
		}
	}()

	return c.NoContent(http.StatusAccepted)
}

// triggerFileTransfer finds the analysis Service by label and POSTs to the
// file-transfer sidecar to initiate a transfer, then polls until complete.
// When the analysis runs with the iRODS CSI driver, the file-transfer sidecar
// is omitted from the Deployment (incluster/deployments.go skips it under
// UseCSIDriver) — iRODS is mounted directly so no porklock transfer is
// required. In that case this returns nil so save-and-exit can proceed to
// resource cleanup.
func (o *Operator) triggerFileTransfer(ctx context.Context, analysisID, reqpath string) error {
	opts := analysisLabelSelector(analysisID)

	hasSidecar, err := o.analysisHasFileTransferSidecar(ctx, analysisID, opts)
	if err != nil {
		return err
	}
	if !hasSidecar {
		log.Infof("no file-transfer sidecar for analysis %s; skipping transfer (CSI-driver deployment)", analysisID)
		return nil
	}

	svcClient := o.clientset.CoreV1().Services(o.namespace)
	svcList, err := svcClient.List(ctx, opts)
	if err != nil {
		return err
	}
	if len(svcList.Items) == 0 {
		return fmt.Errorf("no service found for analysis %s", analysisID)
	}

	svc := svcList.Items[0]
	base := &url.URL{Scheme: "http", Host: fmt.Sprintf("%s.%s:%d", svc.Name, svc.Namespace, constants.FileTransfersPort)}
	client := filetransfer.Client{HTTP: transferHTTPClient, Sleep: pollSleep}
	return client.Run(ctx, base, reqpath, "analysis "+analysisID)
}

// analysisHasFileTransferSidecar reports whether the analysis Deployment
// includes the file-transfer (porklock) sidecar container. CSI-driver
// deployments omit the sidecar entirely, in which case any caller-side
// transfer request should become a no-op rather than dialing a port no
// pod is listening on. Returns (false, nil) when no Deployment exists
// — by the time save-and-exit fires the Deployment is expected to be
// present, but absence is treated as "nothing to transfer" so cleanup
// can still proceed.
func (o *Operator) analysisHasFileTransferSidecar(ctx context.Context, analysisID string, opts metav1.ListOptions) (bool, error) {
	depList, err := o.clientset.AppsV1().Deployments(o.namespace).List(ctx, opts)
	if err != nil {
		return false, fmt.Errorf("listing deployments for analysis %s: %w", analysisID, err)
	}
	for _, dep := range depList.Items {
		for _, c := range dep.Spec.Template.Spec.Containers {
			if c.Name == constants.FileTransfersContainerName {
				return true, nil
			}
		}
	}
	return false, nil
}
