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
	"github.com/ReCasaOS/CasaOS-VirtManagement/pkg/hostpci"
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

// threeCards is twoCards and an AMD card alone in group 2: two of them can be
// reserved, the box keeping the third.
func threeCards() map[string]string {
	m := twoCards()
	for k, v := range map[string]string{
		"pci/0000:02:00.0/class":        "0x030000",
		"pci/0000:02:00.0/vendor":       "0x1002",
		"pci/0000:02:00.0/device":       "0x73bf",
		"pci/0000:02:00.0/driver":       "->../../drivers/amdgpu",
		"pci/0000:02:00.0/iommu_group":  "->../../../iommu/2",
		"iommu/2/devices/0000:02:00.0/": "",
	} {
		m[k] = v
	}
	return m
}

// nodeDouble stands for libvirt's node devices: it records the calls ("detach
// pci_0000_01_00_0"), and binds the function to vfio-pci on a detach and to
// "host" on a re-attach, as the kernel would. fail and block are keyed by call.
type nodeDouble struct {
	pci   string
	mu    sync.Mutex
	calls []string
	fail  map[string]error         // what the call answers, the function staying where it is
	block map[string]chan struct{} // the call waits until it is closed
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

func (d *nodeDouble) do(call, name, driver string) error {
	d.record(call + " " + name)
	if c := d.block[call+" "+name]; c != nil {
		<-c
	}
	if err := d.fail[call+" "+name]; err != nil {
		return err
	}
	a := strings.TrimPrefix(name, "pci_") // 0000_01_00_0
	link := filepath.Join(d.pci, a[:4]+":"+a[5:7]+":"+a[8:10]+"."+a[11:], "driver")
	_ = os.Remove(link)
	_ = os.Symlink("../../drivers/"+driver, link)
	return nil
}

func (d *nodeDouble) Detach(name string) error   { return d.do("detach", name, "vfio-pci") }
func (d *nodeDouble) Reattach(name string) error { return d.do("reattach", name, "host") }

// blockOn makes the call wait until the returned func is called (at the latest when the test ends).
func (d *nodeDouble) blockOn(t *testing.T, call string) (unblock func()) {
	c := make(chan struct{})
	if d.block == nil {
		d.block = map[string]chan struct{}{}
	}
	d.block[call] = c
	var once sync.Once
	unblock = func() { once.Do(func() { close(c) }) }
	t.Cleanup(unblock)
	return unblock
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

func hostGPUs(t *testing.T, s *VMs) codegen.HostGPUs {
	t.Helper()
	gpus, err := s.HostGPUs()
	if err != nil {
		t.Fatal(err)
	}
	return gpus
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

// driverOf is the driver a function of the fake /sys is bound to.
func driverOf(t *testing.T, s *VMs, function string) string {
	t.Helper()
	target, err := os.Readlink(filepath.Join(s.sysPCI, function, "driver"))
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Base(target)
}

// waitSettled waits until the card is no longer uncertain.
func waitSettled(t *testing.T, s *VMs, address string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if uncertain, _ := s.gpuMarks.get(address); !uncertain {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("still uncertain after libvirt answered")
		}
	}
}

func TestReserveDetachesEveryFunction(t *testing.T) {
	s, d := gpuVMs(t, twoCards(), nil)

	gpus, err := s.ReserveGPU(nvidiaCard, true)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"detach pci_0000_01_00_0", "detach pci_0000_01_00_1"}
	if !slices.Equal(d.recorded(), want) {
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

	// reserved again: nothing asked of libvirt, one entry still
	if _, err := s.ReserveGPU(nvidiaCard, true); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(d.recorded(), want) {
		t.Fatalf("reserved twice: calls %v", d.recorded())
	}
	if got := s.reservedGPUs(); len(got) != 1 {
		t.Fatalf("reserved twice: %v", got)
	}
}

func TestReserveSecondFunctionFails(t *testing.T) {
	s, d := gpuVMs(t, twoCards(), nil)
	d.fail = map[string]error{"detach pci_0000_01_00_1": errors.New("Requested operation is not valid: device busy")}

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
		if b := cardOf(t, hostGPUs(t, s), nvidiaCard).Blocker; b == nil || string(*b) != name {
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

func TestSecondCardOfTwoIsRefused(t *testing.T) {
	s, d := gpuVMs(t, twoCards(), nil)

	if _, err := s.ReserveGPU(nvidiaCard, true); err != nil {
		t.Fatal(err)
	}
	if b := cardOf(t, hostGPUs(t, s), intelCard).Blocker; b == nil || string(*b) != "only_card" {
		t.Fatalf("the box's last card: blocker %v", b)
	}
	if _, err := s.ReserveGPU(intelCard, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("the box's last card reserved: %v", err)
	}
	if len(d.recorded()) != 2 {
		t.Fatalf("calls %v", d.recorded())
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
	unblock := d.blockOn(t, "detach pci_0000_01_00_1")

	_, err := s.ReserveGPU(nvidiaCard, true)
	if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "did not let go of the card in 20ms") {
		t.Fatalf("err %v, want the timeout", err)
	}
	if c := cardOf(t, hostGPUs(t, s), nvidiaCard); c.Uncertain == nil || !*c.Uncertain || c.Reserved {
		t.Fatalf("after the timeout: %+v", c)
	}
	// nothing given back while libvirt has not answered: the hung call may still take the function
	if want := []string{"detach pci_0000_01_00_0", "detach pci_0000_01_00_1"}; !slices.Equal(d.recorded(), want) {
		t.Fatalf("calls %v, want %v", d.recorded(), want)
	}

	// the lock is free: the same card is refused at once, another one is not held up
	if _, err := s.ReserveGPU(nvidiaCard, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("a second try while libvirt has not answered: %v", err)
	}
	if _, err := s.ReserveGPU(intelCard, false); !errors.Is(err, libvirt.ErrUnavailable) {
		t.Fatalf("another card: %v, want libvirt unavailable", err)
	}

	// libvirt answers at last, taking the function: every function goes back, the late one first
	unblock()
	waitSettled(t, s, nvidiaCard)
	want := []string{"detach pci_0000_01_00_0", "detach pci_0000_01_00_1", "reattach pci_0000_01_00_1", "reattach pci_0000_01_00_0"}
	if !slices.Equal(d.recorded(), want) {
		t.Fatalf("calls %v, want %v", d.recorded(), want)
	}
	for _, f := range []string{nvidiaCard, "0000:01:00.1"} {
		if got := driverOf(t, s, f); got != "host" {
			t.Fatalf("%s is on %s", f, got)
		}
	}
	if c := cardOf(t, hostGPUs(t, s), nvidiaCard); c.Reserved || c.Uncertain != nil {
		t.Fatalf("after libvirt answered: %+v", c)
	}
	for _, f := range []string{s.gpuStateFile, s.gpuAppsFile} {
		if _, err := os.Stat(f); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s written: %v", f, err)
		}
	}
}

func TestRollbackReattachIsBounded(t *testing.T) {
	s, d := gpuVMs(t, threeCards(), nil)
	s.detachLimit = 20 * time.Millisecond
	d.fail = map[string]error{"detach pci_0000_01_00_1": errors.New("device busy")}
	unblock := d.blockOn(t, "reattach pci_0000_01_00_0")

	done := make(chan error, 1)
	go func() { _, err := s.ReserveGPU(nvidiaCard, true); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "device busy") {
			t.Fatalf("err %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a hung re-attach holds the call")
	}
	if uncertain, _ := s.gpuMarks.get(nvidiaCard); !uncertain {
		t.Fatal("not uncertain while the re-attach hangs")
	}
	if _, err := s.ReserveGPU("0000:02:00.0", true); err != nil {
		t.Fatalf("the lock is held: %v", err)
	}

	unblock()
	waitSettled(t, s, nvidiaCard)
	if got := driverOf(t, s, nvidiaCard); got != "host" {
		t.Fatalf("%s is on %s", nvidiaCard, got)
	}
}

func TestResumeDetachesAgain(t *testing.T) {
	s, d := gpuVMs(t, twoCards(), nil)
	writeState(t, s, reservedGPU{Address: nvidiaCard, VendorID: "10de", DeviceID: "2206"})

	s.ResumeReservations()

	if want := []string{"detach pci_0000_01_00_0", "detach pci_0000_01_00_1"}; !slices.Equal(d.recorded(), want) {
		t.Fatalf("calls %v, want %v", d.recorded(), want)
	}
	if got := readFile(t, s.gpuAppsFile); got != nvidiaCard+"\n" {
		t.Fatalf("apps file %q", got)
	}

	// already on vfio-pci: nothing asked
	s.ResumeReservations()
	if len(d.recorded()) != 2 {
		t.Fatalf("calls %v", d.recorded())
	}
}

func TestResumeMovedAndAbsent(t *testing.T) {
	s, d := gpuVMs(t, twoCards(), nil)
	d.fail = map[string]error{"detach pci_0000_00_02_0": errors.New("device busy")}
	const movedFrom, gone = "0000:03:00.0", "0000:05:00.0"
	writeState(t, s,
		reservedGPU{Address: movedFrom, VendorID: "10de", DeviceID: "2206"}, // the NVIDIA card, now at 01:00.0
		reservedGPU{Address: gone, VendorID: "1002", DeviceID: "73bf"},      // no such card in the box
		reservedGPU{Address: intelCard, VendorID: "8086", DeviceID: "9a49"}, // here, libvirt refuses
	)
	if err := os.WriteFile(s.gpuAppsFile, []byte(movedFrom+"\n"+gone+"\n"+intelCard+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	s.ResumeReservations()

	if want := []string{"detach pci_0000_00_02_0"}; !slices.Equal(d.recorded(), want) {
		t.Fatalf("calls %v, want %v", d.recorded(), want)
	}
	gpus := hostGPUs(t, s)
	if c := cardOf(t, gpus, movedFrom); !c.Reserved || c.Moved == nil || !*c.Moved || c.Pending != nil || c.Name != "NVIDIA GPU (10de:2206)" {
		t.Fatalf("moved: %+v", c)
	}
	if c := cardOf(t, gpus, nvidiaCard); c.Reserved {
		t.Fatalf("the moved card is taken where it is now: %+v", c)
	}
	if c := cardOf(t, gpus, gone); !c.Reserved || c.Moved != nil || c.Pending == nil || *c.Pending != "not in this box now" {
		t.Fatalf("absent: %+v", c)
	}
	if c := cardOf(t, gpus, intelCard); !c.Reserved || c.Pending == nil || !strings.Contains(*c.Pending, "device busy") {
		t.Fatalf("refused: %+v", c)
	}

	// apps lose only the card that is where it was reserved; the state file keeps all three
	if got := readFile(t, s.gpuAppsFile); got != intelCard+"\n" {
		t.Fatalf("apps file %q", got)
	}
	if got := s.reservedGPUs(); len(got) != 3 {
		t.Fatalf("state file %v", got)
	}
}

func TestResumeBrokenStateFile(t *testing.T) {
	s, d := gpuVMs(t, twoCards(), nil)
	writeState(t, s)
	if err := os.WriteFile(s.gpuStateFile, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}

	s.ResumeReservations()

	if len(d.recorded()) != 0 {
		t.Fatalf("calls %v", d.recorded())
	}
	for _, c := range hostGPUs(t, s).Cards {
		if c.Reserved {
			t.Fatalf("reserved from a broken file: %+v", c)
		}
	}

	// a file that cannot be read is not overwritten
	if _, err := s.ReserveGPU(nvidiaCard, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("reserve over a broken file: %v", err)
	}
	if got := readFile(t, s.gpuStateFile); got != "{not json" || len(d.recorded()) != 0 {
		t.Fatalf("file %q, calls %v", got, d.recorded())
	}
}

func TestStateFileDropsBadAddresses(t *testing.T) {
	s, _ := gpuVMs(t, twoCards(), nil)
	writeState(t, s, reservedGPU{Address: "../../etc", VendorID: "10de", DeviceID: "2206"}, reservedGPU{Address: nvidiaCard, VendorID: "10de", DeviceID: "2206"})

	if got := s.reservedGPUs(); len(got) != 1 || got[0].Address != nvidiaCard {
		t.Fatalf("entries %v", got)
	}
}

func TestAppsFileIsAtomicAndWorldReadable(t *testing.T) {
	s, _ := gpuVMs(t, threeCards(), nil)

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
	writeEntries(t, s, reservedGPU{Address: nvidiaCard, VendorID: "10de", DeviceID: "2206"})
	return s, d
}

func writeEntries(t *testing.T, s *VMs, entries ...reservedGPU) {
	t.Helper()
	cards, _ := hostpci.List(s.sysPCI, s.sysIOMMU)
	if err := s.writeGPUFiles(entries, cards); err != nil {
		t.Fatal(err)
	}
}

func TestDriverReleaseRefusedWhileAVMRuns(t *testing.T) {
	s, d := reservedTwoCards(t, testDriverConn(t))
	holderVM(t, s, true)

	if c := cardOf(t, hostGPUs(t, s), nvidiaCard); c.VmTitle == nil || *c.VmTitle != "GPU holder" {
		t.Fatalf("the VM is not named on the card: %+v", c)
	}

	_, err := s.ReserveGPU(nvidiaCard, false)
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

	// a card on its host driver is not given back again
	if _, err := s.ReserveGPU(nvidiaCard, false); err != nil || len(d.recorded()) != 2 {
		t.Fatalf("release of a card on the host: %v, calls %v", err, d.recorded())
	}

	// a reserved card that moved, or is gone, is given back by forgetting it
	writeEntries(t, s, reservedGPU{Address: "0000:03:00.0", VendorID: "10de", DeviceID: "2206"}, reservedGPU{Address: "0000:05:00.0", VendorID: "1002", DeviceID: "73bf"})
	for _, a := range []string{"0000:03:00.0", "0000:05:00.0"} {
		if _, err := s.ReserveGPU(a, false); err != nil {
			t.Fatal(err)
		}
	}
	if len(d.recorded()) != 2 || len(s.reservedGPUs()) != 0 {
		t.Fatalf("calls %v, state %v", d.recorded(), s.reservedGPUs())
	}
}

func TestDriverReleaseTriesEveryFunction(t *testing.T) {
	s, d := reservedTwoCards(t, testDriverConn(t))
	d.fail = map[string]error{"reattach pci_0000_01_00_0": errors.New("device busy")}

	_, err := s.ReserveGPU(nvidiaCard, false)
	if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "device busy") {
		t.Fatalf("err %v, want a conflict with libvirt's words", err)
	}
	if want := []string{"reattach pci_0000_01_00_0", "reattach pci_0000_01_00_1"}; !slices.Equal(d.recorded(), want) {
		t.Fatalf("calls %v, want %v", d.recorded(), want)
	}
	if got := readFile(t, s.gpuAppsFile); got != "" || len(s.reservedGPUs()) != 0 {
		t.Fatalf("files not updated: apps %q, state %v", got, s.reservedGPUs())
	}
}
