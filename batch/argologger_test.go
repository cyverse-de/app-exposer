package batch

import (
	"testing"

	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
)

func TestArgoLevel(t *testing.T) {
	tests := []struct {
		in   logrus.Level
		want logging.Level
	}{
		{logrus.TraceLevel, logging.Debug},
		{logrus.DebugLevel, logging.Debug},
		{logrus.InfoLevel, logging.Info},
		{logrus.WarnLevel, logging.Warn},
		{logrus.ErrorLevel, logging.Error},
		{logrus.FatalLevel, logging.Error},
		{logrus.PanicLevel, logging.Error},
	}
	for _, tt := range tests {
		t.Run(tt.in.String(), func(t *testing.T) {
			assert.Equal(t, tt.want, argoLevel(tt.in))
		})
	}
}
