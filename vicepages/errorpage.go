package vicepages

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/labstack/echo/v4"
)

// errorPageData is the template data for the styled HTML error page.
type errorPageData struct {
	Code    int
	Title   string // http.StatusText(code), e.g. "Forbidden"
	Message string // specific message; blank when it would only duplicate Title
}

// ErrorPageHTML renders the branded error page for the given status code and
// message. The caller is responsible for writing it with the matching status
// code. The message is dropped when it merely repeats the status text so the
// heading and body don't say the same thing twice.
func ErrorPageHTML(code int, message string) (string, error) {
	return TitledErrorPageHTML(code, http.StatusText(code), message)
}

// TitledErrorPageHTML renders the branded error page with a heading of its
// own, for errors whose status text would say less than a plain title.
func TitledErrorPageHTML(code int, title, message string) (string, error) {
	if message == title {
		message = ""
	}
	return render(errorTemplate, errorPageData{Code: code, Title: title, Message: message})
}

// ErrorCodeMessage extracts the status code and a user-facing message from an
// error, as Echo's DefaultHTTPErrorHandler does, so every error page agrees.
func ErrorCodeMessage(err error) (int, string) {
	code, msg := http.StatusInternalServerError, ""
	var he *echo.HTTPError
	if errors.As(err, &he) {
		code = he.Code
		if s, ok := he.Message.(string); ok {
			msg = s
		} else if he.Message != nil {
			msg = fmt.Sprint(he.Message)
		}
	}
	if msg == "" {
		msg = http.StatusText(code)
	}
	return code, msg
}
