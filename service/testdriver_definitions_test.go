package service

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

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
