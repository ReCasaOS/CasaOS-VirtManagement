package service

// These tests run the service against libvirt's test driver: a libvirtd that
// answers test:///default keeps domains, networks and pools in memory and
// starts no QEMU, so they need no KVM. They are skipped unless
// VIRT_TEST_LIBVIRT_URI is set (CI sets it to test:///default);
// VIRT_TEST_LIBVIRT_SOCKET is the daemon's socket, /run/libvirt/libvirt-sock
// when unset.

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS-VirtManagement/codegen"
	"github.com/ReCasaOS/CasaOS-VirtManagement/pkg/config"
	"github.com/ReCasaOS/CasaOS-VirtManagement/pkg/firewall"
	"github.com/ReCasaOS/CasaOS-VirtManagement/pkg/libvirt"
	"github.com/google/uuid"
)

// iptablesCalls records what the firewall would have run.
type iptablesCalls struct {
	mu    sync.Mutex
	stdin []string
}

func (c *iptablesCalls) run(_ context.Context, stdin string, _ string, _ ...string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if stdin != "" {
		c.stdin = append(c.stdin, stdin)
	}

	return "", nil
}

func (c *iptablesCalls) last() string {
	c.mu.Lock()
	defer c.mu.Unlock()

	if len(c.stdin) == 0 {
		return ""
	}

	return c.stdin[len(c.stdin)-1]
}

// testDriverVMs connects to the test driver and returns the service on it,
// with the iptables calls it makes. The driver starts with one running domain
// called "test"; what a test creates, it deletes.
func testDriverVMs(t *testing.T) (*VMs, *iptablesCalls) {
	t.Helper()

	// no MessageBus: an event that cannot be published is only logged
	return testDriverVMsOn(t, testDriverConn(t), NewEvents(t.TempDir()))
}

// testDriverVMsOn is testDriverVMs on a given connection and events.
func testDriverVMsOn(t *testing.T, conn *libvirt.Conn, events *Events) (*VMs, *iptablesCalls) {
	t.Helper()

	oldPath := config.StorageInfo.Path
	config.StorageInfo.Path = t.TempDir()
	t.Cleanup(func() { config.StorageInfo.Path = oldPath })

	net, err := libvirt.ParseNetworkSpec("casaos", "casaos0", "192.168.123.0/24")
	if err != nil {
		t.Fatal(err)
	}

	// no iptables in a test: the rules are only recorded
	calls := &iptablesCalls{}
	fw := firewall.NewWithRunner(calls.run, filepath.Join(t.TempDir(), "ip_forward"))

	return NewVMs(t.Context(), conn, events, net, fw), calls
}

func TestDriverList(t *testing.T) {
	vms, _ := testDriverVMs(t)

	list, err := vms.List()
	if err != nil {
		t.Fatal(err)
	}

	if !slices.ContainsFunc(list, func(vm codegen.VM) bool { return vm.Name == "test" }) {
		t.Fatalf("the test driver's own domain is not listed: %+v", list)
	}
}

func TestDriverLifecycle(t *testing.T) {
	vms, _ := testDriverVMs(t)

	start := false
	vm, importing, err := vms.Create(codegen.VMCreate{Title: "CI machine", Vcpus: 1, MemoryMib: 256, DiskGib: 1, Start: &start})
	if err != nil {
		t.Fatal(err)
	}
	if importing {
		t.Fatal("a blank disk is not an import")
	}
	if vm.Title != "CI machine" || string(vm.State) != libvirt.StateShutOff {
		t.Fatalf("created %+v", vm)
	}

	id := vm.Id

	for _, step := range []struct {
		action codegen.VMAction
		state  string
	}{
		{codegen.Start, libvirt.StateRunning},
		{codegen.Pause, libvirt.StatePaused},
		{codegen.Resume, libvirt.StateRunning},
		{codegen.ForceOff, libvirt.StateShutOff},
	} {
		got, err := vms.ChangeState(id, step.action)
		if err != nil {
			t.Fatalf("%s: %v", step.action, err)
		}
		if string(got.State) != step.state {
			t.Fatalf("%s: the VM is %s, want %s", step.action, got.State, step.state)
		}
	}

	if _, err := vms.Delete(id, true); err != nil {
		t.Fatal(err)
	}

	if _, err := vms.Get(id); err == nil {
		t.Fatal("the VM is still there after delete")
	}
}

func TestDriverDeleteRunning(t *testing.T) {
	vms, _ := testDriverVMs(t)

	vm, _, err := vms.Create(codegen.VMCreate{Title: "running", Vcpus: 1, MemoryMib: 256, DiskGib: 1})
	if err != nil {
		t.Fatal(err)
	}
	id := vm.Id

	if _, err := vms.Delete(id, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("delete of a running VM: %v, want a conflict", err)
	}

	if _, err := vms.ChangeState(id, codegen.ForceOff); err != nil {
		t.Fatal(err)
	}
	if _, err := vms.Delete(id, true); err != nil {
		t.Fatal(err)
	}
}

func TestDriverUpdateAndPorts(t *testing.T) {
	vms, calls := testDriverVMs(t)

	start := false
	vm, _, err := vms.Create(codegen.VMCreate{Title: "ports", Vcpus: 1, MemoryMib: 256, DiskGib: 1, Start: &start})
	if err != nil {
		t.Fatal(err)
	}
	id := vm.Id
	t.Cleanup(func() { _, _ = vms.Delete(id, true) })

	if vm.Network == nil || !vm.Network.Casaos || vm.Network.Ip == nil || !strings.HasPrefix(*vm.Network.Ip, "192.168.123.") {
		t.Fatalf("a new VM is on the CasaOS network with a fixed address: %+v", vm.Network)
	}

	title, vcpus, memory := "ports, renamed", 2, 512
	vm, err = vms.Update(id, codegen.VMUpdate{Title: &title, Vcpus: &vcpus, MemoryMib: &memory})
	if err != nil {
		t.Fatal(err)
	}
	if vm.Title != title || vm.Vcpus == nil || *vm.Vcpus != vcpus || vm.MemoryMib == nil || *vm.MemoryMib != memory {
		t.Fatalf("updated %+v", vm)
	}

	// a VM starts with the host only when asked to, and stops doing so when asked
	if vm.Autostart == nil || *vm.Autostart {
		t.Fatalf("a new VM does not start with the host: %+v", vm.Autostart)
	}
	for _, on := range []bool{true, false} {
		vm, err = vms.Update(id, codegen.VMUpdate{Autostart: &on})
		if err != nil {
			t.Fatal(err)
		}
		if vm.Autostart == nil || *vm.Autostart != on {
			t.Fatalf("autostart %v: %+v", on, vm.Autostart)
		}
	}

	vm, err = vms.SetPorts(id, []codegen.PortForward{{Protocol: codegen.Tcp, HostPort: 58222, GuestPort: 22}})
	if err != nil {
		t.Fatal(err)
	}
	if vm.Ports == nil || len(*vm.Ports) != 1 || (*vm.Ports)[0].HostPort != 58222 {
		t.Fatalf("ports %+v", vm.Ports)
	}

	rules := calls.last()
	if !strings.Contains(rules, "--dport 58222") || !strings.Contains(rules, *vm.Network.Ip+":22") {
		t.Fatalf("the forward is not in the rules applied:\n%s", rules)
	}

	// a host port is forwarded to one VM only; this one is created to start with the host
	autostart := true
	other, _, err := vms.Create(codegen.VMCreate{Title: "other", Vcpus: 1, MemoryMib: 256, DiskGib: 1, Start: &start, Autostart: &autostart})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = vms.Delete(other.Id, true) })
	if other.Autostart == nil || !*other.Autostart {
		t.Fatalf("created to start with the host: %+v", other.Autostart)
	}

	if _, err := vms.SetPorts(other.Id, []codegen.PortForward{{Protocol: codegen.Tcp, HostPort: 58222, GuestPort: 22}}); !errors.Is(err, ErrInvalid) && !errors.Is(err, ErrConflict) {
		t.Fatalf("the same host port for a second VM: %v, want a refusal", err)
	}
}

func TestDriverShares(t *testing.T) {
	vms, _ := testDriverVMs(t)
	_, media, _ := shareRoots(t)
	cam := filepath.Join(media, "sda1", "data_cam")

	saved := virtiofsd
	t.Cleanup(func() { virtiofsd = saved })

	start := false
	vm, _, err := vms.Create(codegen.VMCreate{Title: "shares", Vcpus: 1, MemoryMib: 256, DiskGib: 1, Start: &start})
	if err != nil {
		t.Fatal(err)
	}
	id := vm.Id
	t.Cleanup(func() { _, _ = vms.Delete(id, true) })

	if vm.Shares == nil || len(*vm.Shares) != 0 {
		t.Fatalf("a new VM shares nothing: %+v", vm.Shares)
	}

	// without virtiofsd nothing changes
	virtiofsd = func() string { return "" }
	if _, err := vms.SetShares(id, []codegen.Share{{Source: cam, Tag: "data_cam"}}); !errors.Is(err, ErrConflict) {
		t.Fatalf("no virtiofsd: %v, want a conflict", err)
	}

	virtiofsd = func() string { return "/usr/libexec/virtiofsd" }
	vm, err = vms.SetShares(id, []codegen.Share{{Source: cam + "/", Tag: "data_cam"}})
	if err != nil {
		t.Fatal(err)
	}
	if vm.Shares == nil || len(*vm.Shares) != 1 || (*vm.Shares)[0] != (codegen.Share{Source: cam, Tag: "data_cam"}) {
		t.Fatalf("shared: %+v", vm.Shares)
	}

	l, dom, err := vms.lookup(id)
	if err != nil {
		t.Fatal(err)
	}
	desc, err := l.DomainGetXMLDesc(dom, 0)
	if err != nil {
		t.Fatal(err)
	}
	d, err := libvirt.ParseDomainXML(desc)
	if err != nil || !d.SharedMemory || d.Metadata == nil {
		t.Fatalf("shared memory on, metadata kept: %v %v %v", d.SharedMemory, d.Metadata, err)
	}

	// a tag or a folder twice, a bad tag, a folder outside: refused, nothing changes
	for _, bad := range [][]codegen.Share{
		{{Source: cam, Tag: "a"}, {Source: cam, Tag: "b"}},
		{{Source: cam, Tag: "a b"}},
		{{Source: "/etc", Tag: "etc"}},
	} {
		if _, err := vms.SetShares(id, bad); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%+v: %v, want ErrInvalid", bad, err)
		}
	}

	vm, err = vms.SetShares(id, []codegen.Share{})
	if err != nil {
		t.Fatal(err)
	}
	if vm.Shares == nil || len(*vm.Shares) != 0 {
		t.Fatalf("stopped sharing: %+v", vm.Shares)
	}
}

// The maintenance around an upgrade of the operating system: every VM that is up is shut
// down, the ones that were running are started again, and the record of them goes.
func TestDriverMaintenance(t *testing.T) {
	vms, _ := testDriverVMs(t)

	oldStats, oldPoll := config.StatsInfo.Path, maintenancePoll
	config.StatsInfo.Path, maintenancePoll = t.TempDir(), 10*time.Millisecond
	t.Cleanup(func() { config.StatsInfo.Path, maintenancePoll = oldStats, oldPoll })

	stateOf := func(name string) string {
		list, err := vms.List()
		if err != nil {
			t.Fatal(err)
		}
		for _, vm := range list {
			if vm.Name == name {
				return string(vm.State)
			}
		}
		t.Fatalf("no VM is called %s", name)
		return ""
	}
	idOf := func(name string) uuid.UUID {
		list, err := vms.List()
		if err != nil {
			t.Fatal(err)
		}
		for _, vm := range list {
			if vm.Name == name {
				return vm.Id
			}
		}
		t.Fatalf("no VM is called %s", name)
		return uuid.UUID{}
	}
	if state, _ := vms.MaintenanceStatus(); state != MaintenanceFailed {
		t.Fatalf("a module that was not asked to prepare says %s", state)
	}
	if got := stateOf("test"); got != libvirt.StateRunning {
		t.Fatalf("the test driver's domain is %s", got)
	}

	for range 2 { // asked twice: the second changes nothing
		if err := vms.PrepareMaintenance(); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	for state, detail := vms.MaintenanceStatus(); state != MaintenanceReady; state, detail = vms.MaintenanceStatus() {
		if state == MaintenanceFailed || time.Now().After(deadline) {
			t.Fatalf("the maintenance is %s (%s)", state, detail)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := stateOf("test"); got != libvirt.StateShutOff {
		t.Fatalf("ready with a VM that is %s", got)
	}

	// no VM is started while the machine is getting ready
	if _, err := vms.ChangeState(idOf("test"), codegen.Start); !errors.Is(err, ErrConflict) {
		t.Errorf("a VM was started during the maintenance: %v", err)
	}

	// prepared again before the resume (the upgrade was refused and tried again): the VM that was running is still the one to start
	if err := vms.PrepareMaintenance(); err != nil {
		t.Fatal(err)
	}

	failed, err := vms.ResumeMaintenance()
	if err != nil || len(failed) != 0 {
		t.Fatalf("resume: %v, %v", failed, err)
	}
	if got := stateOf("test"); got != libvirt.StateRunning {
		t.Errorf("after the resume the VM is %s", got)
	}
	if _, err := os.Stat(maintenanceFile()); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the record is still there: %v", err)
	}
	if failed, err := vms.ResumeMaintenance(); err != nil || len(failed) != 0 {
		t.Errorf("a second resume: %v, %v", failed, err)
	}
}

// A VM that is still up when resume is called, in the boot it was asked to shut down in, may
// be on its way down: the record is kept and the caller told to come back. After a restart of
// the machine a VM that runs is as it was, and one that was deleted is named.
func TestDriverMaintenanceWaitsForAVMThatIsStillGoingDown(t *testing.T) {
	vms, _ := testDriverVMs(t)

	oldStats, oldBoot := config.StatsInfo.Path, bootID
	config.StatsInfo.Path, bootID = t.TempDir(), func() string { return "boot-1" }
	t.Cleanup(func() { config.StatsInfo.Path, bootID = oldStats, oldBoot })

	list, err := vms.List()
	if err != nil || len(list) == 0 {
		t.Fatal(err)
	}
	id := list[0].Id.String()
	if err := writeRecord(maintenanceRecord{Running: []string{id, "6a1f0c3e-0000-4000-8000-000000000001"}, Boot: "boot-1"}); err != nil {
		t.Fatal(err)
	}

	if _, err := vms.ResumeMaintenance(); !errors.Is(err, ErrConflict) {
		t.Fatalf("resume with a VM that may be going down: %v", err)
	}
	if _, err := os.Stat(maintenanceFile()); err != nil {
		t.Fatalf("the record went: %v", err)
	}

	bootID = func() string { return "boot-2" }
	gone, err := vms.ResumeMaintenance()
	if err != nil || len(gone) != 0 {
		t.Fatalf("resume after a restart: %v, %v", gone, err)
	}
	if _, err := os.Stat(maintenanceFile()); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the record is still there: %v", err)
	}
}
