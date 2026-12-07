package service

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	golibvirt "github.com/digitalocean/go-libvirt"

	"github.com/ReCasaOS/CasaOS-VirtManagement/pkg/vmstats"
)

// definitionFiles is the names in dir, sorted.
func definitionFiles(t *testing.T, dir string) []string {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	slices.Sort(names)

	return names
}

func indexIn(t *testing.T, dir string) DefinitionIndex {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join(dir, definitionsIndex))
	if err != nil {
		t.Fatal(err)
	}
	var index DefinitionIndex
	if err := json.Unmarshal(raw, &index); err != nil {
		t.Fatal(err)
	}

	return index
}

// twoVMs is a UEFI VM with one snapshot and a BIOS one, and where the first keeps its variables.
func twoVMs(t *testing.T) []definitionOf {
	t.Helper()

	nvram := filepath.Join(t.TempDir(), "1a2b_VARS.fd")
	for path, content := range map[string]string{nvram: "vars", nvramCopy(nvram, "s1"): "vars at s1"} {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	return []definitionOf{
		{Entry: DefinitionEntry{Name: "1a2b", UUID: "u1", Title: "Windows 11", Autostart: true, Address: "192.168.123.5", Disks: []string{"/DATA/VM/1a2b.qcow2"}},
			XML: "<domain>one</domain>", NVRAM: nvram, Snapshots: []string{"s1", "gone"}},
		{Entry: DefinitionEntry{Name: "3c4d", UUID: "u2", Title: "Debian", Disks: []string{"/DATA/VM/3c4d.qcow2", "/DATA/VM/3c4d-1.qcow2"}}, XML: "<domain>two</domain>"},
	}
}

func TestTheCopyHoldsOneSetOfFilesPerVM(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "definitions")
	vms := twoVMs(t)
	if err := writeDefinitions(dir, vms); err != nil {
		t.Fatal(err)
	}

	want := []string{"1a2b.nvram", "1a2b.nvram.snapshot-s1", "1a2b.xml", "3c4d.xml", "index.json"}
	if got := definitionFiles(t, dir); !slices.Equal(got, want) {
		t.Fatalf("files: %v, want %v", got, want)
	}
	for name, content := range map[string]string{"1a2b.xml": "<domain>one</domain>", "1a2b.nvram": "vars", "1a2b.nvram.snapshot-s1": "vars at s1"} {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(raw) != content {
			t.Errorf("%s: %q, %v", name, raw, err)
		}
		if info, _ := os.Stat(filepath.Join(dir, name)); info.Mode().Perm() != 0o600 {
			t.Errorf("%s: mode %v", name, info.Mode().Perm())
		}
	}
	if info, _ := os.Stat(dir); info.Mode().Perm() != 0o700 {
		t.Errorf("folder: mode %v", info.Mode().Perm())
	}

	index := indexIn(t, dir)
	if len(index.VMs) != 2 || index.VMs[0].Name != "1a2b" || index.VMs[0].Title != "Windows 11" || !index.VMs[0].Autostart ||
		index.VMs[0].Address != "192.168.123.5" || index.VMs[0].UUID != "u1" || !slices.Equal(index.VMs[1].Disks, vms[1].Entry.Disks) {
		t.Errorf("index: %+v", index)
	}
}

func TestAVMThatLeftIsRemovedFromTheCopy(t *testing.T) {
	dir := t.TempDir()
	vms := twoVMs(t)
	if err := writeDefinitions(dir, vms); err != nil {
		t.Fatal(err)
	}
	if err := writeDefinitions(dir, vms[1:]); err != nil {
		t.Fatal(err)
	}

	if got := definitionFiles(t, dir); !slices.Equal(got, []string{"3c4d.xml", "index.json"}) {
		t.Fatalf("files: %v", got)
	}
}

func TestASnapshotThatLeftLosesItsVariables(t *testing.T) {
	dir := t.TempDir()
	vms := twoVMs(t)
	if err := writeDefinitions(dir, vms); err != nil {
		t.Fatal(err)
	}
	vms[0].Snapshots = nil
	if err := writeDefinitions(dir, vms); err != nil {
		t.Fatal(err)
	}

	if slices.Contains(definitionFiles(t, dir), "1a2b.nvram.snapshot-s1") {
		t.Fatal("the variables of a snapshot that is gone are still copied")
	}
}

func TestANameThatIsNotAVMNameIsNeverWritten(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "definitions")
	vms := []definitionOf{{Entry: DefinitionEntry{Name: "../out"}, XML: "x"}, {Entry: DefinitionEntry{Name: "ok"}, XML: "y"}}
	if err := writeDefinitions(dir, vms); err != nil {
		t.Fatal(err)
	}

	if got := definitionFiles(t, dir); !slices.Equal(got, []string{"index.json", "ok.xml"}) {
		t.Fatalf("files: %v", got)
	}
	if index := indexIn(t, dir); len(index.VMs) != 1 || index.VMs[0].Name != "ok" {
		t.Errorf("index: %+v", index)
	}
}

func TestForgettingAVMTakesItOutOfTheCopy(t *testing.T) {
	dir := t.TempDir()
	if err := writeDefinitions(dir, twoVMs(t)); err != nil {
		t.Fatal(err)
	}
	if err := forgetDefinitions(dir, []string{"1a2b", "never-there", "../x"}); err != nil {
		t.Fatal(err)
	}

	if got := definitionFiles(t, dir); !slices.Equal(got, []string{"3c4d.xml", "index.json"}) {
		t.Fatalf("files: %v", got)
	}
	if index := indexIn(t, dir); len(index.VMs) != 1 || index.VMs[0].Name != "3c4d" {
		t.Errorf("index: %+v", index)
	}
}

func TestForgettingWithoutACopyIsNotAnError(t *testing.T) {
	if err := forgetDefinitions(filepath.Join(t.TempDir(), "none"), []string{"1a2b"}); err != nil {
		t.Fatal(err)
	}
}

func TestTheChangeHookHearsWhatChangesADefinition(t *testing.T) {
	e := NewEvents(t.TempDir())
	var statsHeard, heard []golibvirt.DomainEventType
	e.OnLifecycle(func(ev vmstats.LifecycleEvent) { statsHeard = append(statsHeard, ev.Event) })
	e.OnChanged(func(ev vmstats.LifecycleEvent) { heard = append(heard, ev.Event) })

	for _, event := range []golibvirt.DomainEventType{golibvirt.DomainEventDefined, golibvirt.DomainEventStarted, golibvirt.DomainEventStopped, golibvirt.DomainEventUndefined} {
		e.HandleLifecycle(vmstats.LifecycleEvent{Name: "1a2b", Event: event})
	}

	if len(statsHeard) != 4 {
		t.Errorf("the statistics heard %v", statsHeard)
	}
	if !slices.Equal(heard, []golibvirt.DomainEventType{golibvirt.DomainEventDefined, golibvirt.DomainEventStopped, golibvirt.DomainEventUndefined}) {
		t.Errorf("the change hook heard %v", heard)
	}
}

// A pass that changes nothing writes nothing: the passes are many.
func TestAFileThatDidNotChangeIsNotWrittenAgain(t *testing.T) {
	name := filepath.Join(t.TempDir(), "a.xml")
	if err := writeFileAtomic(name, []byte("same")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(name), 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Dir(name), 0o700) })
	before, _ := os.Stat(name)

	if err := writeFileAtomic(name, []byte("same")); err != nil {
		t.Fatalf("the same content was written again: %v", err)
	}
	if after, _ := os.Stat(name); !os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) {
		t.Error("the file was replaced")
	}
}
