package httphandlers

import (
	"errors"
	"net/http"

	"github.com/cyverse-de/app-exposer/common"
	"github.com/cyverse-de/app-exposer/imagecheck"
	"github.com/labstack/echo/v4"
)

// AgentImageCheckRequest names an agent tool's image and the working
// directory recorded for it, if any.
type AgentImageCheckRequest struct {
	Image            string `json:"image"`
	WorkingDirectory string `json:"working_directory"`
}

// CheckAgentImageHandler checks an agent tool's image when the tool is saved.
//
//	@ID				check-agent-image
//	@Summary		Checks an agent tool's image
//	@Description	Resolves the image's tag to the digest an agent launch runs, and checks
//	@Description	that the working directory is the image's WORKDIR. An empty working
//	@Description	directory takes the image's WORKDIR, which must not be /. The image must
//	@Description	be stored in the DE's registry. A failed check is a 400 whose error_code
//	@Description	says why.
//	@Accept			json
//	@Produce		json
//	@Param			request	body		AgentImageCheckRequest	true	"The image and working directory"
//	@Success		200		{object}	imagecheck.AgentImage
//	@Failure		400		{object}	common.ErrorResponse
//	@Failure		502		{object}	common.ErrorResponse	"The registry couldn't be read"
//	@Router			/agent-images/check [post]
func (h *HTTPHandlers) CheckAgentImageHandler(c echo.Context) error {
	var req AgentImageCheckRequest
	if err := c.Bind(&req); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "the request body must be JSON with image and working_directory")
	}

	img, err := h.imageChecker.CheckAgentImage(c.Request().Context(), req.Image, req.WorkingDirectory)
	var failed *imagecheck.Error
	if errors.As(err, &failed) {
		return common.ErrorResponse{Message: failed.Message, ErrorCode: failed.Code}
	}
	if err != nil {
		log.Errorf("error checking agent image %q; Harbor may be unavailable or app-exposer's Harbor credentials wrong: %v", req.Image, err)
		return echo.NewHTTPError(http.StatusBadGateway, "the image registry couldn't be read")
	}
	return c.JSON(http.StatusOK, img)
}
