package substrateop

import (
	"net/http"

	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/labstack/echo/v4"
)

// HandleSaveAndExit deletes the analysis. substrate-operator moves no files,
// so there are no outputs to save: users copy their work out themselves.
func (o *Operator) HandleSaveAndExit(c echo.Context) error {
	id := opapi.AnalysisID(c.Param(opapi.AnalysisIDParam))
	if _, ok := o.cache.Get(id); !ok {
		return echo.NewHTTPError(http.StatusNotFound, "analysis "+string(id)+" not found")
	}
	log.Infof("save-and-exit requested for analysis %s; deleting it, since this operator has no file transfers", id)
	if err := o.remove(c.Request().Context(), id); err != nil {
		return err
	}
	return c.NoContent(http.StatusAccepted)
}
