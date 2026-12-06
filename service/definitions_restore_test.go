package service

import (
	"os"
	"path/filepath"
	"testing"
)

// copyWith writes a copy of the definitions holding vms, each with a disk at
// the path its entry gives, which exists only when asked.
func copyWith(t *testing.T, vms ...definitionOf) string {
	t.Helper()

	dir := filepath.Join(t.TempDir(), "definitions")
	if err := writeDefinitions(dir, vms); err != nil {
		t.Fatal(err)
	}

	return dir
}

func noDomain(string, string) bool { return false }

func TestAVMAlreadyHereIsLeft(t *testing.T) {
	entry := DefinitionEntry{Name: "1a2b", UUID: "u1", Title: "Windows 11"}

	byName := planRestore(entry, []string{"/nowhere.qcow2"}, func(name, _ string) bool { return name == "1a2b" })
	byUUID := planRestore(entry, nil, func(_, uuid string) bool { return uuid == "u1" })
	for _, got := range []RestoredVM{byName, byUUID} {
		if got.State != StatePresent || got.Name != "1a2b" || got.Title != "Windows 11" {
			t.Errorf("%+v", got)
		}
	}
}

func TestAMissingDiskIsNamed(t *testing.T) {
	there := filepath.Join(t.TempDir(), "1a2b.qcow2")
	if err := os.WriteFile(there, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	gone := filepath.Join(t.TempDir(), "1a2b-1.qcow2")

	got := planRestore(DefinitionEntry{Name: "1a2b"}, []string{there, gone}, noDomain)
	if got.State != StateMissingDisk || got.Detail != gone {
		t.Fatalf("%+v", got)
	}

	if got := planRestore(DefinitionEntry{Name: "1a2b"}, []string{there}, noDomain); got.State != "" {
		t.Fatalf("a VM with its disks is not to define: %+v", got)
	}
}

func TestAnEntryNamedOutsideTheFolderIsDropped(t *testing.T) {
	dir := copyWith(t, definitionOf{Entry: DefinitionEntry{Name: "ok"}, XML: "<domain/>"})
	raw := `{"vms":[{"name":"../x","title":"Evil"},{"name":"ok","title":"Fine"}]}`
	if err := os.WriteFile(filepath.Join(dir, definitionsIndex), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	index, err := readDefinitionIndex(dir)
	if err != nil || len(index.VMs) != 1 || index.VMs[0].Name != "ok" {
		t.Fatalf("%+v %v", index, err)
	}
}

func TestAnUnreadableIndexIsAnError(t *testing.T) {
	dir := t.TempDir()
	if _, err := readDefinitionIndex(dir); err == nil {
		t.Error("no index, no error")
	}
	if err := os.WriteFile(filepath.Join(dir, definitionsIndex), []byte(`{"vms":[{"na`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readDefinitionIndex(dir); err == nil {
		t.Error("a cut index, no error")
	}
}

func TestTheVariablesGoBackWhereTheDefinitionKeepsThem(t *testing.T) {
	src := t.TempDir()
	for name, content := range map[string]string{"1a2b.nvram": "vars", "1a2b.nvram.snapshot-s1": "at s1", "1a2b.nvram.snapshot-..": "x", "9z.nvram": "other"} {
		if err := os.WriteFile(filepath.Join(src, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	nvram := filepath.Join(t.TempDir(), "qemu", "nvram", "1a2b_VARS.fd")

	placed, err := placeNVRAM(src, "1a2b", nvram)
	if err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{nvram: "vars", nvram + ".snapshot-s1": "at s1"} {
		if raw, err := os.ReadFile(path); err != nil || string(raw) != content {
			t.Errorf("%s: %q %v", path, raw, err)
		}
	}
	if len(placed) != 2 {
		t.Errorf("placed %v", placed)
	}

	removeAll(placed)
	if _, err := os.Stat(nvram); !os.IsNotExist(err) {
		t.Error("the variables of a refused VM are left behind")
	}
}

func TestAVMWithoutVariablesPlacesNothing(t *testing.T) {
	if placed, err := placeNVRAM(t.TempDir(), "1a2b", filepath.Join(t.TempDir(), "x_VARS.fd")); err != nil || len(placed) != 0 {
		t.Fatalf("%v %v", placed, err)
	}
	if placed, err := placeNVRAM(t.TempDir(), "1a2b", ""); err != nil || len(placed) != 0 {
		t.Fatalf("%v %v", placed, err)
	}
}
