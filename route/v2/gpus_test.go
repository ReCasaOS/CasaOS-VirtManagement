package v2

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/ReCasaOS/CasaOS-VirtManagement/pkg/libvirt"
	"github.com/ReCasaOS/CasaOS-VirtManagement/service"
	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
)

// putBy is a PUT of body, as JSON, by the account userID from outside the box.
func putBy(userID, body string) echo.Context {
	request := httptest.NewRequest(http.MethodPut, "/", strings.NewReader(body))
	request.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	request.RemoteAddr = "203.0.113.5:40000"
	request.Header.Set("user_id", userID)
	return echo.New().NewContext(request, httptest.NewRecorder())
}

// An account that is not the administrator is refused the GPU routes.
func TestGPURoutesAreTheAdministrators(t *testing.T) {
	rolesRuntime(t, true)
	conn := libvirt.New(nil, "")
	v := NewVirtManagement(conn, service.NewVMs(t.Context(), conn, service.NewEvents(t.TempDir()), libvirt.NetworkSpec{}, nil), nil)

	list := caller("2", false)
	if err := v.ListHostGPUs(list); err != nil || list.Response().Status != http.StatusForbidden {
		t.Fatalf("GET by a user: %v %d", err, list.Response().Status)
	}
	reserve := caller("2", false)
	if err := v.ReserveHostGPU(reserve, "0000:01:00.0"); err != nil || reserve.Response().Status != http.StatusForbidden {
		t.Fatalf("PUT by a user: %v %d", err, reserve.Response().Status)
	}
	give := caller("2", false)
	if err := v.SetGPUs(give, uuid.New()); err != nil || give.Response().Status != http.StatusForbidden {
		t.Fatalf("PUT a VM's cards by a user: %v %d", err, give.Response().Status)
	}
	bad := putBy("1", `{"devices":[{"address":"0000:01:00"}]}`)
	if err := v.SetGPUs(bad, uuid.New()); err != nil || bad.Response().Status != http.StatusBadRequest {
		t.Fatalf("PUT a bad address by the administrator: %v %d", err, bad.Response().Status)
	}
	admin := caller("1", false)
	if err := v.ListHostGPUs(admin); err != nil || admin.Response().Status != http.StatusOK {
		t.Fatalf("GET by the administrator: %v %d", err, admin.Response().Status)
	}
}

// The administrator sets a VM's cards: an empty list on a VM CasaOS created, off, answers 200.
func TestDriverSetGPUsRoute(t *testing.T) {
	uri := os.Getenv("VIRT_TEST_LIBVIRT_URI")
	if uri == "" {
		t.Skip("VIRT_TEST_LIBVIRT_URI is not set")
	}
	socket := os.Getenv("VIRT_TEST_LIBVIRT_SOCKET")
	if socket == "" {
		socket = "/run/libvirt/libvirt-sock"
	}
	logger.LogInitConsoleOnly()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	conn := libvirt.New([]string{socket}, uri)
	go conn.Run(ctx)
	deadline := time.Now().Add(10 * time.Second)
	lv, err := conn.Get()
	for err != nil && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
		lv, err = conn.Get()
	}
	if err != nil {
		t.Fatal(err)
	}
	dom, err := lv.DomainDefineXML(`<domain type="test"><name>gpu4-route</name><metadata><casaos:vm xmlns:casaos="` + libvirt.MetadataNamespace + `"><casaos:firmware>uefi</casaos:firmware></casaos:vm></metadata><memory unit="MiB">64</memory><os><type>hvm</type></os></domain>`)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lv.DomainUndefineFlags(dom, 0) })

	rolesRuntime(t, true)
	v := NewVirtManagement(conn, service.NewVMs(t.Context(), conn, service.NewEvents(t.TempDir()), libvirt.NetworkSpec{}, nil), nil)
	put := putBy("1", `{"devices":[]}`)
	if err := v.SetGPUs(put, uuid.UUID(dom.UUID)); err != nil || put.Response().Status != http.StatusOK {
		t.Fatalf("PUT by the administrator: %v %d", err, put.Response().Status)
	}
}
