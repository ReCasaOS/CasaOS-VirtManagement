package service

import (
	"bytes"
	"os"
	"sync"
	"testing"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"go.uber.org/zap/zapcore"
)

// logBuffer keeps what the service logs, for a test to read; late goroutines write to it.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// logs is everything the service logged during the tests.
var logs logBuffer

// TestMain sets the logger once, before any test: swapping it while a late
// goroutine logs would be a data race. LogInitConsoleOnly first spends its
// once, so a test calling it again changes nothing.
func TestMain(m *testing.M) {
	logger.LogInitConsoleOnly()
	logger.LogInitWithWriterSyncers(zapcore.AddSync(os.Stdout), zapcore.AddSync(&logs))
	os.Exit(m.Run())
}
