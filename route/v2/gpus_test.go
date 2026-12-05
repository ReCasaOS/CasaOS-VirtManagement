package v2

import (
	"net/http"
	"testing"

	"github.com/ReCasaOS/CasaOS-VirtManagement/pkg/libvirt"
	"github.com/ReCasaOS/CasaOS-VirtManagement/service"
	"github.com/google/uuid"
)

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
	admin := caller("1", false)
	if err := v.ListHostGPUs(admin); err != nil || admin.Response().Status != http.StatusOK {
		t.Fatalf("GET by the administrator: %v %d", err, admin.Response().Status)
	}
}
