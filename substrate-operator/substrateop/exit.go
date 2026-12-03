package substrateop

import (
	"context"
	"fmt"
	"net/http"

	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/labstack/echo/v4"
)

// HandleSaveAndExit deletes the analysis in the background. substrate-operator
// moves no files, so there are no outputs to save: users copy their work out
// themselves. Like vice-operator, it answers 202 at once, and an analysis this
// replica hasn't seen yet is still deleted.
func (o *Operator) HandleSaveAndExit(c echo.Context) error {
	id := opapi.AnalysisID(c.Param(opapi.AnalysisIDParam))
	if _, inFlight := o.exiting.LoadOrStore(id, struct{}{}); !inFlight {
		log.Infof("save-and-exit requested for analysis %s; deleting it, since this operator has no file transfers", id)
		o.background("save-and-exit of analysis "+string(id), func(ctx context.Context) error {
			defer o.exiting.Delete(id)
			if err := o.remove(ctx, id); err != nil {
				return fmt.Errorf("the analysis is still there, probably because ateapi or the k8s API is unavailable; delete it to retry: %w", err)
			}
			return nil
		})
	}
	return c.NoContent(http.StatusAccepted)
}
