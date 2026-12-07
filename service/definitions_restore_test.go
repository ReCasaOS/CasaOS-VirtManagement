package service

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ReCasaOS/CasaOS-VirtManagement/pkg/libvirt"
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

func noDomain(string, string) (bool, error) { return false, nil }

// nvramIn has libvirt keep the UEFI variables in a temporary folder.
func nvramIn(t *testing.T) string {
	t.Helper()

	old := nvramHome
	nvramHome = filepath.Join(t.TempDir(), "qemu", "nvram")
	t.Cleanup(func() { nvramHome = old })

	return nvramHome
}

func TestAVMAlreadyHereIsLeft(t *testing.T) {
	entry := DefinitionEntry{Name: "1a2b", UUID: "u1", Title: "Windows 11"}

	byName := planRestore(entry, []string{"/nowhere.qcow2"}, func(name, _ string) (bool, error) { return name == "1a2b", nil })
	byUUID := planRestore(entry, nil, func(_, uuid string) (bool, error) { return uuid == "u1", nil })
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
	nvram := filepath.Join(nvramIn(t), "1a2b_VARS.fd")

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
	if placed, err := placeNVRAM(t.TempDir(), "1a2b", filepath.Join(nvramIn(t), "x_VARS.fd")); err != nil || len(placed) != 0 {
		t.Fatalf("%v %v", placed, err)
	}
	if placed, err := placeNVRAM(t.TempDir(), "1a2b", ""); err != nil || len(placed) != 0 {
		t.Fatalf("%v %v", placed, err)
	}
}

// A lookup that fails says nothing of the VM: it may be here, and running.
func TestALookupThatFailsTouchesNothing(t *testing.T) {
	got := planRestore(DefinitionEntry{Name: "1a2b"}, nil, func(string, string) (bool, error) { return false, errors.New("connection closed") })
	if got.State != StateRefused || !strings.Contains(got.Detail, "connection closed") {
		t.Fatalf("%+v", got)
	}
}

func TestVariablesAlreadyHereAreNeverReplaced(t *testing.T) {
	src := t.TempDir()
	for name, content := range map[string]string{"1a2b.nvram": "from the backup", "1a2b.nvram.snapshot-s1": "at s1"} {
		if err := os.WriteFile(filepath.Join(src, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	nvram := filepath.Join(nvramIn(t), "1a2b_VARS.fd")
	if err := os.MkdirAll(filepath.Dir(nvram), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nvram, []byte("of this machine"), 0o600); err != nil {
		t.Fatal(err)
	}

	placed, err := placeNVRAM(src, "1a2b", nvram)
	if err != nil {
		t.Fatal(err)
	}
	removeAll(placed) // what a refused definition does
	if raw, err := os.ReadFile(nvram); err != nil || string(raw) != "of this machine" {
		t.Errorf("the variables of this machine: %q %v", raw, err)
	}
	if len(placed) != 1 || placed[0] != nvram+".snapshot-s1" {
		t.Errorf("placed %v", placed)
	}
}

func TestVariablesAreWrittenNowhereButLibvirtsFolder(t *testing.T) {
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "1a2b.nvram"), []byte("* * * * * root x"), 0o600); err != nil {
		t.Fatal(err)
	}
	home := nvramIn(t)
	outside := filepath.Join(t.TempDir(), "cron.d", "x")

	for _, nvram := range []string{outside, filepath.Join(home, "..", "x"), filepath.Join(home, "sub", "x"), "x_VARS.fd"} {
		placed, err := placeNVRAM(src, "1a2b", nvram)
		if err == nil || len(placed) != 0 {
			t.Errorf("%s: placed %v, error %v", nvram, placed, err)
		}
	}
	if _, err := os.Stat(filepath.Dir(outside)); !os.IsNotExist(err) {
		t.Error("a folder was made outside libvirt's")
	}
}

func TestALinkInTheCopyIsNotFollowed(t *testing.T) {
	src := t.TempDir()
	secret := filepath.Join(t.TempDir(), "shadow")
	if err := os.WriteFile(secret, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(src, "1a2b.nvram")); err != nil {
		t.Skip("no symlinks here")
	}
	nvram := filepath.Join(nvramIn(t), "1a2b_VARS.fd")

	placed, err := placeNVRAM(src, "1a2b", nvram)
	if err != nil || len(placed) != 0 {
		t.Fatalf("%v %v", placed, err)
	}
	if _, err := os.Stat(nvram); !os.IsNotExist(err) {
		t.Error("the file behind the link was copied")
	}
}

const ours = `<metadata><casaos:vm xmlns:casaos="https://recasaos.github.io/xmlns/vm/1"/></metadata>`

func TestOnlyAVMOfThisModuleIsDefined(t *testing.T) {
	for name, tc := range map[string]struct {
		xml string
		why string
	}{
		"ours":           {`<domain type='kvm'><name>a</name>` + ours + `<devices><disk type='file' device='disk'><source file='/DATA/VM/a.qcow2'/></disk><disk type="file" device="cdrom"/></devices></domain>`, ""},
		"not ours":       {`<domain type='kvm'><name>a</name></domain>`, "it is not a virtual machine of this module"},
		"qemu arguments": {`<domain type='kvm' xmlns:qemu='http://libvirt.org/schemas/domain/qemu/1.0'><name>a</name>` + ours + `<qemu:commandline><qemu:arg value='-x'/></qemu:commandline></domain>`, "it passes arguments of its own to QEMU"},
		"a host device":  {`<domain type='kvm'><name>a</name>` + ours + `<devices><disk type='block' device='disk'><source dev='/dev/sda'/></disk></devices></domain>`, "it has a disk that is not a file"},
		"a network disk": {`<domain type='kvm'><name>a</name>` + ours + `<devices><disk device='disk' type="network"/></devices></domain>`, "it has a disk that is not a file"},
	} {
		d, err := libvirt.ParseDomainXML(tc.xml)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if why := foreign(tc.xml, d); why != tc.why {
			t.Errorf("%s: %q, want %q", name, why, tc.why)
		}
	}
}
