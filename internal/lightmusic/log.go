package lightmusic

import (
	"fmt"
	"log/slog"
)

type eventLogger struct{}

func (eventLogger) Printf(format string, args ...any) {
	slog.Info("lightmusic", "message", fmt.Sprintf(format, args...))
}
func (eventLogger) Print(args ...any) { slog.Info("lightmusic", "message", fmt.Sprint(args...)) }

var log eventLogger
