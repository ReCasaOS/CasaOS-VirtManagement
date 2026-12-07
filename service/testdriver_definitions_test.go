package service

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	golibvirt "github.com/digitalocean/go-libvirt"

	"github.com/ReCasaOS/CasaOS-VirtManagement/codegen"
	"github.com/ReCasaOS/CasaOS-VirtManagement/pkg/config"
	"github.com/ReCasaOS/CasaOS-VirtManagement/pkg/vmstats"
)

// definitionsDir points the copy of the definitions at a temporary folder.
func definitionsDir(t *testing.T) string {
	t.Helper()

	old := config.DefinitionsInfo.Path
	config.DefinitionsInfo.Path = filepath.Join(t.TempDir(), "definitions")
	t.Cleanup(func() { config.DefinitionsInfo.Path = old })

	return config.DefinitionsInfo.Path
}

func TestDriverTheCopyFollowsLibvirt(t *testing.T) {
	vms, _ := testDriverVMs(t)
	dir := definitionsDir(t)

	// libvirt has no VM of ours: a copy that names one is the only record of it, and stays
	if err := writeDefinitions(dir, []definitionOf{{Entry: DefinitionEntry{Name: "old1", Title: "Before"}, XML: "<domain/>"}}); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(dir, definitionsIndex))
	if err := vms.SyncDefinitions(); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(filepath.Join(dir, definitionsIndex))
	if !bytes.Equal(before, after) || !slices.Contains(definitionFiles(t, dir), "old1.xml") {
		t.Fatalf("an empty libvirt changed the copy: %s", after)
	}

	start, autostart := false, true
	vm, _, err := vms.Create(codegen.VMCreate{Title: "CI machine", Vcpus: 1, MemoryMib: 256, DiskGib: 1, Start: &start, Autostart: &autostart})
	if err != nil {
		t.Fatal(err)
	}
	deleted := false
	t.Cleanup(func() {
		if !deleted {
			_, _ = vms.Delete(vm.Id, true)
		}
	})

	if err := vms.SyncDefinitions(); err != nil {
		t.Fatal(err)
	}
	index := indexIn(t, dir)
	if len(index.VMs) != 1 {
		t.Fatalf("index: %+v", index)
	}
	got := index.VMs[0]
	if got.Name != vm.Name || got.Title != "CI machine" || got.UUID != vm.Id.String() || !got.Autostart || len(got.Disks) != 1 || !strings.HasSuffix(got.Disks[0], vm.Name+".qcow2") {
		t.Errorf("entry: %+v", got)
	}
	desc, err := os.ReadFile(filepath.Join(dir, vm.Name+".xml"))
	if err != nil || !strings.Contains(string(desc), "<name>"+vm.Name+"</name>") || !strings.Contains(string(desc), "casaos") {
		t.Errorf("definition: %v %s", err, desc)
	}
	if slices.Contains(definitionFiles(t, dir), "old1.xml") {
		t.Error("a VM libvirt no longer has is still in the copy")
	}

	if _, err := vms.Delete(vm.Id, true); err != nil {
		t.Fatal(err)
	}
	deleted = true
	vms.DefinitionChanged(vmstats.LifecycleEvent{Name: vm.Name, Event: golibvirt.DomainEventUndefined})
	vms.definitionsPass()

	if index := indexIn(t, dir); len(index.VMs) != 0 {
		t.Errorf("a deleted VM is still in the index: %+v", index)
	}
	if got := definitionFiles(t, dir); !slices.Equal(got, []string{definitionsIndex}) {
		t.Errorf("a deleted VM left files: %v", got)
	}
}

// savedCopy creates a VM that is off, copies the definitions as a backup
// would take them, and returns the VM and that copy.
func savedCopy(t *testing.T, vms *VMs) (codegen.VM, string) {
	t.Helper()

	dir := definitionsDir(t)
	l, err := vms.conn.Get()
	if err != nil {
		t.Fatal(err)
	}
	vms.PrepareNetwork(t.Context(), l)

	start, autostart := false, true
	vm, _, err := vms.Create(codegen.VMCreate{Title: "CI machine", Vcpus: 1, MemoryMib: 256, DiskGib: 1, Start: &start, Autostart: &autostart})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = vms.ChangeState(vm.Id, codegen.ForceOff)
		_, _ = vms.Delete(vm.Id, true)
	})
	if vm.Network == nil || vm.Network.Ip == nil {
		t.Fatalf("the VM has no fixed address: %+v", vm.Network)
	}

	if err := vms.SyncDefinitions(); err != nil {
		t.Fatal(err)
	}
	saved := filepath.Join(t.TempDir(), "saved")
	if err := os.CopyFS(saved, os.DirFS(dir)); err != nil {
		t.Fatal(err)
	}

	return vm, saved
}

func TestDriverDefinitionsComeBack(t *testing.T) {
	vms, _ := testDriverVMs(t)
	vm, saved := savedCopy(t, vms)
	l, _ := vms.conn.Get()

	// the system disk is lost: libvirt forgets the VM, its disk stays
	if _, err := vms.Delete(vm.Id, false); err != nil {
		t.Fatal(err)
	}
	if _, err := vms.Get(vm.Id); err == nil {
		t.Fatal("the VM is still defined")
	}
	// the test driver keeps volumes in memory: the disk a real libvirt would have left is made here
	disks := indexIn(t, saved).VMs[0].Disks
	if err := os.WriteFile(disks[0], nil, 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := vms.RestoreDefinitions(l, saved)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || out[0].State != StateRestored || out[0].Name != vm.Name || out[0].Title != "CI machine" || len(out[0].Notes) != 0 {
		t.Fatalf("%+v", out)
	}

	back, err := vms.Get(vm.Id)
	if err != nil {
		t.Fatalf("the VM did not come back under its id: %v", err)
	}
	if back.Name != vm.Name || back.Title != vm.Title || back.Network == nil || back.Network.Ip == nil || *back.Network.Ip != *vm.Network.Ip ||
		back.Network.Mac == nil || vm.Network.Mac == nil || *back.Network.Mac != *vm.Network.Mac {
		t.Errorf("came back as %+v (network %+v), was %+v (network %+v)", back, back.Network, vm, vm.Network)
	}
	if back.Autostart == nil || !*back.Autostart {
		t.Error("it no longer starts with the box")
	}
	if string(back.State) != "running" {
		t.Errorf("a VM that starts with the box was left %s", back.State)
	}

	again, err := vms.RestoreDefinitions(l, saved)
	if err != nil || len(again) != 1 || again[0].State != StatePresent {
		t.Fatalf("a second pass: %+v %v", again, err)
	}
}

func TestDriverAVMWithoutItsDiskIsNotDefined(t *testing.T) {
	vms, _ := testDriverVMs(t)
	vm, saved := savedCopy(t, vms)
	l, _ := vms.conn.Get()

	if _, err := vms.Delete(vm.Id, true); err != nil {
		t.Fatal(err)
	}

	out, err := vms.RestoreDefinitions(l, saved)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || out[0].State != StateMissingDisk || !strings.HasSuffix(out[0].Detail, vm.Name+".qcow2") {
		t.Fatalf("%+v", out)
	}
	if _, err := vms.Get(vm.Id); err == nil {
		t.Fatal("a VM without its disk was defined")
	}
}

// What another process changes in libvirt raises no event here: -restore-definitions
// gives a VM its address and its autostart after the event of its definition.
func TestDriverTheCopyCatchesWhatNoEventTold(t *testing.T) {
	vms, _ := testDriverVMs(t)
	vm, _ := savedCopy(t, vms)
	dir := config.DefinitionsInfo.Path
	if !indexIn(t, dir).VMs[0].Autostart {
		t.Fatal("the VM of the copy was to start with the box")
	}

	old := definitionsEvery
	definitionsEvery = 20 * time.Millisecond
	t.Cleanup(func() { definitionsEvery = old })
	// the loop is over before the folder of the copy is given back
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); vms.RunDefinitions(ctx) }()
	t.Cleanup(func() { stop(); <-done })

	l, _ := vms.conn.Get()
	dom, err := l.DomainLookupByName(vm.Name)
	if err != nil {
		t.Fatal(err)
	}
	if err := setAutostart(l, dom, false); err != nil {
		t.Fatal(err)
	}

	for end := time.Now().Add(5 * time.Second); indexIn(t, dir).VMs[0].Autostart; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the copy never saw the change")
		}
	}
}
