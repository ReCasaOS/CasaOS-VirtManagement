package route

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ReCasaOS/CasaOS-Common/external"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/ReCasaOS/CasaOS-VirtManagement/pkg/config"
	"github.com/ReCasaOS/CasaOS-VirtManagement/pkg/libvirt"
	"github.com/ReCasaOS/CasaOS-VirtManagement/service"
)

// The GPU routes are wired: no PUT reaches a card, as the service reads this
// machine's own /sys here and libvirt is not there.
func TestGPURoutes(t *testing.T) {
	logger.LogInitConsoleOnly()
	runtime := t.TempDir()
	previous := config.CommonInfo.RuntimePath
	config.CommonInfo.RuntimePath = runtime
	t.Cleanup(func() { config.CommonInfo.RuntimePath = previous })
	if err := os.WriteFile(filepath.Join(runtime, external.InternalSecretFilename), []byte("s3cret"), 0o600); err != nil {
		t.Fatal(err)
	}

	conn := libvirt.New(nil, "")
	vms := service.NewVMs(t.Context(), conn, service.NewEvents(runtime), libvirt.NetworkSpec{}, nil)
	router := InitV2Router(conn, vms, nil)

	send := func(method, path, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, "/v2/virt_management"+path, strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.RemoteAddr = "127.0.0.1:40000"
		request.Header.Set("Authorization", "Internal s3cret")
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder
	}

	if r := send(http.MethodGet, "/host/gpus", ""); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `"supported"`) {
		t.Fatalf("GET /host/gpus: %d %s", r.Code, r.Body)
	}
	for _, c := range []struct {
		path, body string
		status     int
	}{
		{"/host/gpus/0000:01:00", `{"reserved":true}`, http.StatusBadRequest},
		{"/host/gpus/x", `{"reserved":false}`, http.StatusBadRequest},
		{"/host/gpus/0000:01:00.0", `{}`, http.StatusBadRequest},
		// reached the service: giving a card back needs libvirt
		{"/host/gpus/0000:01:00.0", `{"reserved":false}`, http.StatusServiceUnavailable},
	} {
		if r := send(http.MethodPut, c.path, c.body); r.Code != c.status {
			t.Errorf("PUT %s %s: %d %s, want %d", c.path, c.body, r.Code, r.Body, c.status)
		}
	}
}
