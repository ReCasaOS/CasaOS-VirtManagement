package service

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS-VirtManagement/codegen"
	"github.com/ReCasaOS/CasaOS-VirtManagement/pkg/libvirt"
)

const (
	nvidiaCard = "0000:01:00.0"
	intelCard  = "0000:00:02.0"
)

// fakeSys builds a /sys under a temp dir from path → content, as pkg/hostpci's
// tests do: a content starting with "->" makes the path a symlink to the rest,
// a path ending in / a folder.
func fakeSys(t *testing.T, files map[string]string) (pci, iommu string) {
	t.Helper()
	root := t.TempDir()
	for p, c := range files {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		switch {
		case strings.HasPrefix(c, "->"):
			if err := os.Symlink(c[2:], full); err != nil {
				t.Fatal(err)
			}
		case strings.HasSuffix(p, "/"):
			if err := os.MkdirAll(full, 0o755); err != nil {
				t.Fatal(err)
			}
		default:
			if err := os.WriteFile(full, []byte(c+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	return filepath.Join(root, "pci"), filepath.Join(root, "iommu")
}

// twoCards is an NVIDIA card and its audio function in group 14, and an Intel
// card alone in group 1: neither is the box's only card.
func twoCards() map[string]string {
	return map[string]string{
		"pci/0000:01:00.0/class":         "0x030000",
		"pci/0000:01:00.0/vendor":        "0x10de",
		"pci/0000:01:00.0/device":        "0x2206",
		"pci/0000:01:00.0/driver":        "->../../drivers/nvidia",
		"pci/0000:01:00.0/iommu_group":   "->../../../iommu/14",
		"pci/0000:01:00.1/class":         "0x040300",
		"pci/0000:01:00.1/vendor":        "0x10de",
		"pci/0000:01:00.1/device":        "0x1aef",
		"pci/0000:01:00.1/driver":        "->../../drivers/snd_hda_intel",
		"pci/0000:01:00.1/iommu_group":   "->../../../iommu/14",
		"iommu/14/devices/0000:01:00.0/": "",
		"iommu/14/devices/0000:01:00.1/": "",
		"pci/0000:00:02.0/class":         "0x030000",
		"pci/0000:00:02.0/vendor":        "0x8086",
		"pci/0000:00:02.0/device":        "0x9a49",
		"pci/0000:00:02.0/driver":        "->../../drivers/i915",
		"pci/0000:00:02.0/iommu_group":   "->../../../iommu/1",
		"pci/0000:00:02.0/boot_vga":      "1",
		"iommu/1/devices/0000:00:02.0/":  "",
	}
}

// nodeDouble stands for libvirt's node devices: it records the calls, and
// binds the function to vfio-pci on a detach and to "host" on a re-attach, as
// the kernel would.
type nodeDouble struct {
	pci   string
	mu    sync.Mutex
	calls []string
	fail  map[string]error         // name → what Detach answers
	block map[string]chan struct{} // name → Detach waits until it is closed
}

func (d *nodeDouble) record(call string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = append(d.calls, call)
}

func (d *nodeDouble) recorded() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.calls)
}

func (d *nodeDouble) bind(name, driver string) {
	a := strings.TrimPrefix(name, "pci_") // 0000_01_00_0
	address := a[:4] + ":" + a[5:7] + ":" + a[8:10] + "." + a[11:]
	link := filepath.Join(d.pci, address, "driver")
	_ = os.Remove(link)
	_ = os.Symlink("../../drivers/"+driver, link)
}

func (d *nodeDouble) Detach(name string) error {
	d.record("detach " + name)
	if c := d.block[name]; c != nil {
		<-c
	}
	if err := d.fail[name]; err != nil {
		return err
	}
	d.bind(name, "vfio-pci")
	return nil
}

func (d *nodeDouble) Reattach(name string) error {
	d.record("reattach " + name)
	d.bind(name, "host")
	return nil
}

// gpuVMs is the service on a fake /sys, with its files in a temp folder whose
// virt-management folder does not exist yet, libvirt's node devices replaced
// by a double, and conn as its libvirt (nil: none).
func gpuVMs(t *testing.T, files map[string]string, conn *libvirt.Conn) (*VMs, *nodeDouble) {
	t.Helper()
	if conn == nil {
		conn = libvirt.New(nil, "")
	}
	pci, iommu := fakeSys(t, files)
	dir := t.TempDir()

	s := NewVMs(t.Context(), conn, NewEvents(t.TempDir()), libvirt.NetworkSpec{}, nil)
	s.sysPCI, s.sysIOMMU = pci, iommu
	s.gpuStateFile = filepath.Join(dir, "virt-management", "reserved-gpus.json")
	s.gpuAppsFile = filepath.Join(dir, "gpu-reserved")
	d := &nodeDouble{pci: pci}
	s.nodeDevs = d

	return s, d
}

func cardOf(t *testing.T, gpus codegen.HostGPUs, address string) codegen.HostGPU {
	t.Helper()
	for _, c := range gpus.Cards {
		if c.Address == address {
			return c
		}
	}
	t.Fatalf("no card %s in %+v", address, gpus.Cards)
	return codegen.HostGPU{}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func writeState(t *testing.T, s *VMs, entries ...reservedGPU) {
	t.Helper()
	data, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(s.gpuStateFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.gpuStateFile, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestReserveDetachesEveryFunction(t *testing.T) {
	s, d := gpuVMs(t, twoCards(), nil)

	gpus, err := s.ReserveGPU(nvidiaCard, true)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"detach pci_0000_01_00_0", "detach pci_0000_01_00_1"}; !slices.Equal(d.recorded(), want) {
		t.Fatalf("calls %v, want %v", d.recorded(), want)
	}

	card := cardOf(t, gpus, nvidiaCard)
	if !card.Reserved || card.Driver == nil || *card.Driver != "vfio-pci" {
		t.Fatalf("after the reservation: %+v", card)
	}
	if got := s.reservedGPUs(); !slices.Equal(got, []reservedGPU{{Address: nvidiaCard, VendorID: "10de", DeviceID: "2206"}}) {
		t.Fatalf("state file %v", got)
	}
	if got := readFile(t, s.gpuAppsFile); got != nvidiaCard+"\n" {
		t.Fatalf("apps file %q", got)
	}

	// reserved again: one entry still
	if _, err := s.ReserveGPU(nvidiaCard, true); err != nil {
		t.Fatal(err)
	}
	if got := s.reservedGPUs(); len(got) != 1 {
		t.Fatalf("reserved twice: %v", got)
	}
}

func TestReserveSecondFunctionFails(t *testing.T) {
	s, d := gpuVMs(t, twoCards(), nil)
	d.fail = map[string]error{"pci_0000_01_00_1": errors.New("Requested operation is not valid: device busy")}

	_, err := s.ReserveGPU(nvidiaCard, true)
	if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "device busy") {
		t.Fatalf("err %v, want a conflict with libvirt's words", err)
	}
	if want := []string{"detach pci_0000_01_00_0", "detach pci_0000_01_00_1", "reattach pci_0000_01_00_0"}; !slices.Equal(d.recorded(), want) {
		t.Fatalf("calls %v, want %v", d.recorded(), want)
	}
	for _, f := range []string{s.gpuStateFile, s.gpuAppsFile} {
		if _, err := os.Stat(f); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s written: %v", f, err)
		}
	}
}

func TestReserveRefusesBlocker(t *testing.T) {
	noIOMMU := twoCards()
	for k := range noIOMMU {
		if strings.HasPrefix(k, "iommu/") || strings.HasSuffix(k, "/iommu_group") {
			delete(noIOMMU, k)
		}
	}
	shared := twoCards()
	shared["pci/0000:02:00.0/class"] = "0x010802"
	shared["pci/0000:02:00.0/iommu_group"] = "->../../../iommu/14"
	shared["iommu/14/devices/0000:02:00.0/"] = ""
	only := twoCards()
	for k := range only {
		if strings.Contains(k, "0000:00:02.0") || strings.HasPrefix(k, "iommu/1/") {
			delete(only, k)
		}
	}

	for name, files := range map[string]map[string]string{"iommu_off": noIOMMU, "group_shared": shared, "only_card": only} {
		s, d := gpuVMs(t, files, nil)
		gpus, err := s.HostGPUs()
		if err != nil {
			t.Fatal(err)
		}
		if b := cardOf(t, gpus, nvidiaCard).Blocker; b == nil || string(*b) != name {
			t.Fatalf("%s: blocker %v", name, b)
		}
		if _, err := s.ReserveGPU(nvidiaCard, true); !errors.Is(err, ErrConflict) {
			t.Fatalf("%s: err %v, want a conflict", name, err)
		}
		if len(d.recorded()) != 0 {
			t.Fatalf("%s: libvirt was asked %v", name, d.recorded())
		}
	}
}

func TestReserveBadAddress(t *testing.T) {
	s, d := gpuVMs(t, twoCards(), nil)
	for _, a := range []string{"0000:01:00", "../../x", "0000:05:00.0"} {
		if _, err := s.ReserveGPU(a, true); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%q: err %v, want invalid", a, err)
		}
	}
	if len(d.recorded()) != 0 {
		t.Fatalf("libvirt was asked %v", d.recorded())
	}
}

func TestReserveTimeout(t *testing.T) {
	s, d := gpuVMs(t, twoCards(), nil)
	s.detachLimit = 20 * time.Millisecond
	release := make(chan struct{})
	d.block = map[string]chan struct{}{"pci_0000_01_00_0": release}
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})

	_, err := s.ReserveGPU(nvidiaCard, true)
	if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "30 seconds") {
		t.Fatalf("err %v, want the timeout", err)
	}
	gpus, err := s.HostGPUs()
	if err != nil {
		t.Fatal(err)
	}
	if c := cardOf(t, gpus, nvidiaCard); c.Uncertain == nil || !*c.Uncertain || c.Reserved {
		t.Fatalf("after the timeout: %+v", c)
	}

	// the lock is free: another card is reserved, the same one is refused at once
	if _, err := s.ReserveGPU(intelCard, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReserveGPU(nvidiaCard, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("a second try while libvirt has not answered: %v", err)
	}
	if got := s.reservedGPUs(); len(got) != 1 || got[0].Address != intelCard {
		t.Fatalf("state file %v", got)
	}

	// libvirt answers at last: no longer uncertain, still not reserved
	close(release)
	for deadline := time.Now().Add(5 * time.Second); ; {
		gpus, _ := s.HostGPUs()
		if c := cardOf(t, gpus, nvidiaCard); c.Uncertain == nil || !*c.Uncertain {
			if c.Reserved {
				t.Fatalf("reserved by a late answer: %+v", c)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("still uncertain after libvirt answered")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestResumeDetachesAgain(t *testing.T) {
	s, d := gpuVMs(t, twoCards(), nil)
	writeState(t, s, reservedGPU{Address: nvidiaCard, VendorID: "10de", DeviceID: "2206"})

	s.ResumeReservations()

	if want := []string{"detach pci_0000_01_00_0", "detach pci_0000_01_00_1"}; !slices.Equal(d.recorded(), want) {
		t.Fatalf("calls %v, want %v", d.recorded(), want)
	}

	// already on vfio-pci: nothing asked
	s.ResumeReservations()
	if len(d.recorded()) != 2 {
		t.Fatalf("calls %v", d.recorded())
	}
}

func TestResumeMovedAndAbsent(t *testing.T) {
	s, d := gpuVMs(t, twoCards(), nil)
	d.fail = map[string]error{"pci_0000_00_02_0": errors.New("device busy")}
	writeState(t, s,
		reservedGPU{Address: nvidiaCard, VendorID: "10de", DeviceID: "2504"},     // another card at this address
		reservedGPU{Address: "0000:05:00.0", VendorID: "10de", DeviceID: "2206"}, // no device there
		reservedGPU{Address: intelCard, VendorID: "8086", DeviceID: "9a49"},      // libvirt refuses
	)

	s.ResumeReservations()

	if want := []string{"detach pci_0000_00_02_0"}; !slices.Equal(d.recorded(), want) {
		t.Fatalf("calls %v, want %v", d.recorded(), want)
	}
	gpus, err := s.HostGPUs()
	if err != nil {
		t.Fatal(err)
	}
	if c := cardOf(t, gpus, nvidiaCard); !c.Reserved || c.Moved == nil || !*c.Moved {
		t.Fatalf("moved: %+v", c)
	}
	if c := cardOf(t, gpus, "0000:05:00.0"); !c.Reserved || c.Pending == nil || *c.Pending != "not in this box now" {
		t.Fatalf("absent: %+v", c)
	}
	if c := cardOf(t, gpus, intelCard); !c.Reserved || c.Pending == nil || !strings.Contains(*c.Pending, "device busy") {
		t.Fatalf("refused: %+v", c)
	}
}

func TestResumeBrokenStateFile(t *testing.T) {
	s, d := gpuVMs(t, twoCards(), nil)
	if err := os.MkdirAll(filepath.Dir(s.gpuStateFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.gpuStateFile, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}

	s.ResumeReservations()

	if len(d.recorded()) != 0 {
		t.Fatalf("calls %v", d.recorded())
	}
	gpus, err := s.HostGPUs()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range gpus.Cards {
		if c.Reserved {
			t.Fatalf("reserved from a broken file: %+v", c)
		}
	}
}

func TestAppsFileIsAtomicAndWorldReadable(t *testing.T) {
	s, _ := gpuVMs(t, twoCards(), nil)

	if _, err := s.ReserveGPU(nvidiaCard, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReserveGPU(intelCard, true); err != nil {
		t.Fatal(err)
	}

	for _, f := range []string{s.gpuStateFile, s.gpuAppsFile} {
		info, err := os.Stat(f)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o644 {
			t.Fatalf("%s: mode %v", f, info.Mode().Perm())
		}
		entries, err := os.ReadDir(filepath.Dir(f))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if p := filepath.Join(filepath.Dir(f), e.Name()); p != s.gpuStateFile && p != s.gpuAppsFile && !e.IsDir() {
				t.Fatalf("left behind: %s", p)
			}
		}
	}
	if got := readFile(t, s.gpuAppsFile); got != nvidiaCard+"\n"+intelCard+"\n" {
		t.Fatalf("apps file %q", got)
	}
}

// holderVM defines, on the test driver, a VM given the NVIDIA card, started
// when run is true.
func holderVM(t *testing.T, s *VMs, run bool) {
	t.Helper()
	l, err := s.conn.Get()
	if err != nil {
		t.Fatal(err)
	}
	dom, err := l.DomainDefineXML(`<domain type="test"><name>gpu-holder</name><title>GPU holder</title><memory unit="MiB">64</memory><os><type>hvm</type></os><devices>` +
		`<hostdev mode="subsystem" type="pci" managed="no"><source><address domain="0x0000" bus="0x01" slot="0x00" function="0x0"/></source></hostdev>` +
		`<hostdev mode="subsystem" type="pci" managed="no"><source><address domain="0x0000" bus="0x01" slot="0x00" function="0x1"/></source></hostdev>` +
		`</devices></domain>`)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = l.DomainDestroy(dom)
		_ = l.DomainUndefineFlags(dom, 0)
	})
	if run {
		if err := l.DomainCreate(dom); err != nil {
			t.Fatal(err)
		}
	}
}

// reservedTwoCards is twoCards with the NVIDIA card on vfio-pci and in both files.
func reservedTwoCards(t *testing.T, conn *libvirt.Conn) (*VMs, *nodeDouble) {
	t.Helper()
	files := twoCards()
	files["pci/0000:01:00.0/driver"] = "->../../drivers/vfio-pci"
	files["pci/0000:01:00.1/driver"] = "->../../drivers/vfio-pci"
	s, d := gpuVMs(t, files, conn)
	if err := s.writeGPUFiles([]reservedGPU{{Address: nvidiaCard, VendorID: "10de", DeviceID: "2206"}}); err != nil {
		t.Fatal(err)
	}
	return s, d
}

func TestDriverReleaseRefusedWhileAVMRuns(t *testing.T) {
	s, d := reservedTwoCards(t, testDriverConn(t))
	holderVM(t, s, true)

	gpus, err := s.HostGPUs()
	if err != nil {
		t.Fatal(err)
	}
	if c := cardOf(t, gpus, nvidiaCard); c.VmTitle == nil || *c.VmTitle != "GPU holder" {
		t.Fatalf("the VM is not named on the card: %+v", c)
	}

	_, err = s.ReserveGPU(nvidiaCard, false)
	if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "GPU holder") {
		t.Fatalf("err %v, want a conflict naming the VM", err)
	}
	if len(d.recorded()) != 0 {
		t.Fatalf("calls %v", d.recorded())
	}
	if got := readFile(t, s.gpuAppsFile); got != nvidiaCard+"\n" {
		t.Fatalf("apps file %q", got)
	}
}

func TestDriverReleaseReattaches(t *testing.T) {
	s, d := reservedTwoCards(t, testDriverConn(t))
	holderVM(t, s, false) // shut off: the card is given back all the same

	gpus, err := s.ReserveGPU(nvidiaCard, false)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"reattach pci_0000_01_00_0", "reattach pci_0000_01_00_1"}; !slices.Equal(d.recorded(), want) {
		t.Fatalf("calls %v, want %v", d.recorded(), want)
	}
	if c := cardOf(t, gpus, nvidiaCard); c.Reserved || c.Driver == nil || *c.Driver != "host" {
		t.Fatalf("after the release: %+v", c)
	}
	if got := s.reservedGPUs(); len(got) != 0 {
		t.Fatalf("state file %v", got)
	}
	if got := readFile(t, s.gpuAppsFile); got != "" {
		t.Fatalf("apps file %q", got)
	}

	// a reserved card no longer in the box is given back by forgetting it
	if err := s.writeGPUFiles([]reservedGPU{{Address: "0000:05:00.0", VendorID: "10de", DeviceID: "2206"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReserveGPU("0000:05:00.0", false); err != nil {
		t.Fatal(err)
	}
	if len(d.recorded()) != 2 || len(s.reservedGPUs()) != 0 {
		t.Fatalf("calls %v, state %v", d.recorded(), s.reservedGPUs())
	}
}
