package batch

import (
	"sync"

	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/sirupsen/logrus"
)

// argoLogger is the logger handed to the Argo client. Without one, Argo v4
// builds its own info-level logger on every client, ignoring --log-level.
// It's built on first use, after main has set the logrus level.
var argoLogger = sync.OnceValue(func() logging.Logger {
	return logging.NewSlogLogger(argoLevel(logrus.GetLevel()), logging.Text)
})

// argoLevel maps a logrus level onto the nearest Argo level.
func argoLevel(l logrus.Level) logging.Level {
	switch {
	case l >= logrus.DebugLevel:
		return logging.Debug
	case l == logrus.InfoLevel:
		return logging.Info
	case l == logrus.WarnLevel:
		return logging.Warn
	default:
		return logging.Error
	}
}
