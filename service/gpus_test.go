package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS-VirtManagement/codegen"
	"github.com/ReCasaOS/CasaOS-VirtManagement/pkg/config"
	"github.com/ReCasaOS/CasaOS-VirtManagement/pkg/hostpci"
	"github.com/ReCasaOS/CasaOS-VirtManagement/pkg/libvirt"
	golibvirt "github.com/digitalocean/go-libvirt"
	"github.com/google/uuid"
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
	s.gpuDevs = &configDouble{}

	return s, d
}

// configDouble stands for libvirt's attach and detach of a device in a
// definition, which its test driver lacks: it defines the domain again with
// the hostdev added or taken out, and records the calls ("attach
// 0000:01:00.0"). fail is keyed by call.
type configDouble struct {
	calls  []string
	fail   map[string]error
	silent bool // a detach answers yes and changes nothing
}

// hostOf is the host address of a hostdev's XML.
func hostOf(hostdev string) string {
	d, err := libvirt.ParseDomainXML("<domain><devices>" + hostdev + "</devices></domain>")
	if err != nil || len(d.PCIHostAddresses) == 0 {
		return ""
	}
	return d.PCIHostAddresses[0]
}

func (c *configDouble) change(l *golibvirt.Libvirt, dom golibvirt.Domain, call string, edit func(string) (string, error)) error {
	c.calls = append(c.calls, call)
	if err := c.fail[call]; err != nil {
		return err
	}
	desc, err := l.DomainGetXMLDesc(dom, golibvirt.DomainXMLInactive)
	if err != nil {
		return err
	}
	if desc, err = edit(desc); err != nil {
		return err
	}
	_, err = l.DomainDefineXML(desc)
	return err
}

func (c *configDouble) Attach(l *golibvirt.Libvirt, dom golibvirt.Domain, device string) error {
	return c.change(l, dom, "attach "+hostOf(device), func(desc string) (string, error) {
		return strings.Replace(desc, "</devices>", device+"</devices>", 1), nil
	})
}

var hostdevRE = regexp.MustCompile(`(?s)<hostdev\b.*?</hostdev>`)

func (c *configDouble) Detach(l *golibvirt.Libvirt, dom golibvirt.Domain, device string) error {
	host := hostOf(device)
	return c.change(l, dom, "detach "+host, func(desc string) (string, error) {
		if c.silent {
			return desc, nil
		}
		found := false
		desc = hostdevRE.ReplaceAllStringFunc(desc, func(h string) string {
			if !found && hostOf(h) == host {
				found = true
				return ""
			}
			return h
		})
		if !found {
			return "", errors.New("device not found")
		}
		return desc, nil
	})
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
	if got := logs.String(); !regexp.MustCompile(`detached late after \S+; the card is given back`).MatchString(got) ||
		!regexp.MustCompile(`libvirt answered about a graphics card's function.*detach.*pci_0000_01_00_1.*elapsed`).MatchString(got) {
		t.Fatalf("the late detach and the calls' times are not logged:\n%s", got)
	}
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

// oneLine: a refusal says "conflict" once, its sentences on one line.
func oneLine(t *testing.T, err error) {
	t.Helper()
	if n := strings.Count(err.Error(), ErrConflict.Error()); n != 1 || strings.Contains(err.Error(), "\n") {
		t.Fatalf("%q: %d prefixes, or several lines", err, n)
	}
}

func TestRollbackReattachIsBounded(t *testing.T) {
	s, d := gpuVMs(t, threeCards(), nil)
	s.detachLimit = 20 * time.Millisecond
	d.fail = map[string]error{
		"detach pci_0000_01_00_1":   errors.New("device busy"),
		"reattach pci_0000_01_00_0": errors.New("late refusal"), // once unblocked
	}
	unblock := d.blockOn(t, "reattach pci_0000_01_00_0")

	done := make(chan error, 1)
	go func() { _, err := s.ReserveGPU(nvidiaCard, true); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "device busy; the box did not take back the card in 20ms") {
			t.Fatalf("err %v", err)
		}
		oneLine(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("a hung re-attach holds the call")
	}
	if uncertain, _ := s.gpuMarks.get(nvidiaCard); !uncertain {
		t.Fatal("not uncertain while the re-attach hangs")
	}
	if _, err := s.ReserveGPU("0000:02:00.0", true); err != nil {
		t.Fatalf("the lock is held: %v", err)
	}

	// libvirt refuses late: the refusal is logged, and where the card is now, as /sys says
	unblock()
	waitSettled(t, s, nvidiaCard)
	if got := driverOf(t, s, nvidiaCard); got != "vfio-pci" {
		t.Fatalf("%s is on %s", nvidiaCard, got)
	}
	got := logs.String()
	if !strings.Contains(got, "late refusal") || !strings.Contains(got, nvidiaCard+"=vfio-pci") {
		t.Fatalf("the late answer is not logged as /sys has it:\n%s", got)
	}
}

func TestResumeSkipsUncertainCard(t *testing.T) {
	s, d := gpuVMs(t, twoCards(), nil)
	writeState(t, s, reservedGPU{Address: nvidiaCard, VendorID: "10de", DeviceID: "2206"})
	s.gpuMarks.set(nvidiaCard, ptrTo(true), nil)

	s.ResumeReservations()

	if len(d.recorded()) != 0 {
		t.Fatalf("libvirt was asked %v about a card it has not answered for", d.recorded())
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
	if c := cardOf(t, gpus, movedFrom); !c.Reserved || c.Moved == nil || !*c.Moved || c.MovedTo == nil || *c.MovedTo != nvidiaCard || c.Pending != nil ||
		c.Name != "NVIDIA GPU (10de:2206)" || len(c.Functions) != 0 || len(c.Strangers) != 0 || c.Blocker != nil {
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

	// apps get every card back, the broken file stays as it is
	if got := readFile(t, s.gpuAppsFile); got != "" {
		t.Fatalf("apps file %q", got)
	}

	// a reservation sets the file that cannot be read aside, and goes on from no reservation
	if _, err := s.ReserveGPU(nvidiaCard, true); err != nil {
		t.Fatalf("reserve over a broken file: %v", err)
	}
	aside, _ := filepath.Glob(s.gpuStateFile + ".broken-*")
	if len(aside) != 1 || readFile(t, aside[0]) != "{not json" {
		t.Fatalf("set aside: %v", aside)
	}
	if got := s.reservedGPUs(); !slices.Equal(got, []reservedGPU{{Address: nvidiaCard, VendorID: "10de", DeviceID: "2206"}}) {
		t.Fatalf("state file %v", got)
	}
	if got := readFile(t, s.gpuAppsFile); got != nvidiaCard+"\n" || len(d.recorded()) != 2 {
		t.Fatalf("apps file %q, calls %v", got, d.recorded())
	}
}

// Resume rewrites the apps file when no card is reserved: a card it still lists is not kept from apps.
func TestResumeNoEntryEmptiesAppsFile(t *testing.T) {
	s, _ := gpuVMs(t, twoCards(), nil)
	writeState(t, s)
	if err := os.WriteFile(s.gpuAppsFile, []byte(nvidiaCard+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s.ResumeReservations()
	if got := readFile(t, s.gpuAppsFile); got != "" {
		t.Fatalf("apps file %q", got)
	}
}

// A give-back over a broken state file sets it aside and goes on from no reservation.
func TestDriverReleaseSetsBrokenFileAside(t *testing.T) {
	s, d := reservedTwoCards(t, testDriverConn(t))
	if err := os.WriteFile(s.gpuStateFile, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := s.ReserveGPU(nvidiaCard, false); err != nil {
		t.Fatal(err)
	}
	if want := []string{"reattach pci_0000_01_00_0", "reattach pci_0000_01_00_1"}; !slices.Equal(d.recorded(), want) {
		t.Fatalf("calls %v, want %v", d.recorded(), want)
	}
	aside, _ := filepath.Glob(s.gpuStateFile + ".broken-*")
	if len(aside) != 1 || readFile(t, aside[0]) != "{not json" {
		t.Fatalf("set aside: %v", aside)
	}
	if got, err := s.readGPUState(); err != nil || len(got) != 0 {
		t.Fatalf("state %v %v", got, err)
	}
	if got := readFile(t, s.gpuAppsFile); got != "" {
		t.Fatalf("apps file %q", got)
	}
	// and the owner can reserve again
	if _, err := s.ReserveGPU(nvidiaCard, true); err != nil {
		t.Fatal(err)
	}
}

// A reserved card that left vfio-pci says so, and a reservation takes it again.
func TestReservedCardOffVFIOIsPending(t *testing.T) {
	s, d := gpuVMs(t, twoCards(), nil) // both functions on their host drivers
	writeEntries(t, s, reservedGPU{Address: nvidiaCard, VendorID: "10de", DeviceID: "2206"})

	if c := cardOf(t, hostGPUs(t, s), nvidiaCard); !c.Reserved || c.Pending == nil || *c.Pending != "not handed to virtual machines now; reserve it again" {
		t.Fatalf("listed as %+v", c)
	}
	if _, err := s.ReserveGPU(nvidiaCard, true); err != nil {
		t.Fatal(err)
	}
	if want := []string{"detach pci_0000_01_00_0", "detach pci_0000_01_00_1"}; !slices.Equal(d.recorded(), want) {
		t.Fatalf("calls %v, want %v", d.recorded(), want)
	}
	if c := cardOf(t, hostGPUs(t, s), nvidiaCard); !c.Reserved || c.Pending != nil {
		t.Fatalf("after the reservation: %+v", c)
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
	d.fail = map[string]error{"reattach pci_0000_01_00_0": errors.New("device busy"), "reattach pci_0000_01_00_1": errors.New("no such device")}

	_, err := s.ReserveGPU(nvidiaCard, false)
	if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "device busy; libvirt could not give 0000:01:00.1 back to the box: no such device") {
		t.Fatalf("err %v, want a conflict with libvirt's words", err)
	}
	oneLine(t, err)
	if want := []string{"reattach pci_0000_01_00_0", "reattach pci_0000_01_00_1"}; !slices.Equal(d.recorded(), want) {
		t.Fatalf("calls %v, want %v", d.recorded(), want)
	}
	if got := readFile(t, s.gpuAppsFile); got != "" || len(s.reservedGPUs()) != 0 {
		t.Fatalf("files not updated: apps %q, state %v", got, s.reservedGPUs())
	}
}

// testVM is a domain gpuDomain defines on the test driver.
type testVM struct {
	name           string
	managed, uefi  bool
	ports          int      // PCIe root ports
	functions      []string // host PCI functions given to it, on the first port
	run, autostart bool
	pause          bool // run, then paused
	hostdevManaged bool // managed="yes", as a VM made outside CasaOS may have
}

// gpuDomain defines v on the test driver, removed when the test ends.
func gpuDomain(t *testing.T, s *VMs, v testVM) (golibvirt.Domain, uuid.UUID) {
	t.Helper()
	l, err := s.conn.Get()
	if err != nil {
		t.Fatal(err)
	}

	var b strings.Builder
	b.WriteString(`<domain type="test"><name>` + v.name + `</name><title>` + v.name + `</title>`)
	if v.managed {
		b.WriteString(`<metadata><casaos:vm xmlns:casaos="` + libvirt.MetadataNamespace + `"><casaos:firmware>uefi</casaos:firmware></casaos:vm></metadata>`)
	}
	b.WriteString(`<memory unit="MiB">64</memory>`)
	if v.uefi {
		b.WriteString(`<os firmware="efi"><type arch="x86_64" machine="q35">hvm</type><loader type="pflash"/></os>`)
	} else {
		b.WriteString(`<os><type arch="x86_64" machine="q35">hvm</type></os>`)
	}
	b.WriteString(`<devices><controller type="pci" index="0" model="pcie-root"/>`)
	for i := 1; i <= v.ports; i++ {
		fmt.Fprintf(&b, `<controller type="pci" index="%d" model="pcie-root-port"/>`, i)
	}
	for _, f := range v.functions {
		x, err := libvirt.BuildPCIHostdevXML(f, 1, int(f[len(f)-1]-'0'), len(v.functions) > 1)
		if err != nil {
			t.Fatal(err)
		}
		if v.hostdevManaged {
			x = strings.Replace(x, `managed="no"`, `managed="yes"`, 1)
		}
		b.WriteString(x)
	}
	b.WriteString(`</devices></domain>`)

	dom, err := l.DomainDefineXML(b.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = l.DomainDestroy(dom)
		_ = l.DomainUndefineFlags(dom, 0)
	})
	if v.autostart {
		if err := l.DomainSetAutostart(dom, 1); err != nil {
			t.Fatal(err)
		}
	}
	if v.run || v.pause {
		if err := l.DomainCreate(dom); err != nil {
			t.Fatal(err)
		}
	}
	if v.pause {
		if err := l.DomainSuspend(dom); err != nil {
			t.Fatal(err)
		}
	}
	return dom, uuid.UUID(dom.UUID)
}

// stateOf is the VM's state as the service says it.
func stateOf(t *testing.T, s *VMs, id uuid.UUID) string {
	t.Helper()
	vm, err := s.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	return string(vm.State)
}

// hostdevsOf is the inactive XML's PCI hostdevs of the VM, one string each.
func hostdevsOf(t *testing.T, s *VMs, dom golibvirt.Domain) []string {
	t.Helper()
	l, err := s.conn.Get()
	if err != nil {
		t.Fatal(err)
	}
	desc, err := l.DomainGetXMLDesc(dom, golibvirt.DomainXMLInactive)
	if err != nil {
		t.Fatal(err)
	}
	return hostdevRE.FindAllString(desc, -1)
}

// guestAddressRE reads a hostdev's guest address back: bus, function, multifunction.
var guestAddressRE = regexp.MustCompile(`<address type=.pci. domain=.0x0000. bus=.(0x[0-9a-f]+). slot=.0x00. function=.(0x[0-7]).( multifunction=.on.)?`)

// reservedThreeCards is threeCards with the NVIDIA (two functions) and AMD
// cards reserved and on vfio-pci, on the test driver.
func reservedThreeCards(t *testing.T) (*VMs, *configDouble) {
	t.Helper()
	files := threeCards()
	for _, f := range []string{"0000:01:00.0", "0000:01:00.1", amdCard} {
		files["pci/"+f+"/driver"] = "->../../drivers/vfio-pci"
	}
	s, _ := gpuVMs(t, files, testDriverConn(t))
	writeEntries(t, s, reservedGPU{Address: nvidiaCard, VendorID: "10de", DeviceID: "2206"}, reservedGPU{Address: amdCard, VendorID: "1002", DeviceID: "73bf"})
	return s, s.gpuDevs.(*configDouble)
}

const amdCard = "0000:02:00.0"

var nvidiaFunctions = []string{nvidiaCard, "0000:01:00.1"}

func gpuIDs(addresses ...string) []codegen.GPUID {
	out := []codegen.GPUID{}
	for _, a := range addresses {
		out = append(out, codegen.GPUID{Address: a})
	}
	return out
}

func TestDriverSetGPUsRefusals(t *testing.T) {
	s, c := reservedThreeCards(t)
	// AMD's entry gone: a card on vfio-pci that is not reserved
	writeEntries(t, s, reservedGPU{Address: nvidiaCard, VendorID: "10de", DeviceID: "2206"})

	_, off := gpuDomain(t, s, testVM{name: "gpu4-off", managed: true, uefi: true, ports: 4})
	_, creating := gpuDomain(t, s, testVM{name: "gpu4-creating", managed: true, uefi: true, ports: 4})
	s.setCreating(creating.String(), true)
	t.Cleanup(func() { s.setCreating(creating.String(), false) })
	_, foreign := gpuDomain(t, s, testVM{name: "gpu4-foreign", uefi: true, ports: 4})
	_, running := gpuDomain(t, s, testVM{name: "gpu4-running", managed: true, uefi: true, ports: 4, run: true})
	_, paused := gpuDomain(t, s, testVM{name: "gpu4-paused", managed: true, uefi: true, ports: 4, pause: true})
	_, bios := gpuDomain(t, s, testVM{name: "gpu4-bios", managed: true, ports: 4})
	_, full := gpuDomain(t, s, testVM{name: "gpu4-full", managed: true, uefi: true})

	for _, k := range []struct {
		name    string
		id      uuid.UUID
		devices []codegen.GPUID
		want    error
		says    string
	}{
		{"being created", creating, gpuIDs(nvidiaCard), ErrConflict, "the VM is still being created"},
		{"not managed", foreign, gpuIDs(nvidiaCard), ErrConflict, "CasaOS did not create this VM"},
		{"running", running, gpuIDs(nvidiaCard), ErrConflict, "turn the VM off first"},
		{"paused", paused, gpuIDs(nvidiaCard), ErrConflict, "the VM is paused; turn the VM off first"},
		{"BIOS", bios, gpuIDs(nvidiaCard), ErrConflict, "a graphics card needs a UEFI VM"},
		{"not an address", off, gpuIDs("0000:01:00"), ErrInvalid, "is not a PCI address"},
		{"no such card", off, gpuIDs("0000:09:00.0"), ErrInvalid, "no graphics card at 0000:09:00.0"},
		{"not reserved", off, gpuIDs(amdCard), ErrConflict, "not reserved"},
		{"not reserved, host driver", off, gpuIDs(intelCard), ErrConflict, "not reserved"},
		{"no free port", full, gpuIDs(nvidiaCard), ErrConflict, "no free PCIe port"},
	} {
		_, err := s.SetGPUs(k.id, k.devices)
		if !errors.Is(err, k.want) || !strings.Contains(err.Error(), k.says) {
			t.Errorf("%s: %v, want %v saying %q", k.name, err, k.want, k.says)
		}
	}

	// uncertain: libvirt has not answered about the card yet
	s.gpuMarks.set(nvidiaCard, ptrTo(true), nil)
	if _, err := s.SetGPUs(off, gpuIDs(nvidiaCard)); !errors.Is(err, ErrConflict) {
		t.Errorf("uncertain card: %v", err)
	}
	s.gpuMarks.set(nvidiaCard, ptrTo(false), nil)

	// in another VM's definition, which is named
	holderVM(t, s, false)
	if _, err := s.SetGPUs(off, gpuIDs(nvidiaCard)); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "GPU holder") {
		t.Errorf("a card another VM has: %v", err)
	}

	if len(c.calls) != 0 {
		t.Fatalf("libvirt was asked %v", c.calls)
	}
}

func TestDriverSetGPUsAttachesAndDetachesEveryFunction(t *testing.T) {
	s, c := reservedThreeCards(t)
	dom, id := gpuDomain(t, s, testVM{name: "gpu4-attach", managed: true, uefi: true, ports: 4})

	vm, err := s.SetGPUs(id, gpuIDs(nvidiaCard, nvidiaCard))
	if err != nil {
		t.Fatal(err)
	}
	if vm.Gpus == nil || len(*vm.Gpus) != 1 {
		t.Fatalf("gpus %+v", vm.Gpus)
	}
	if g := (*vm.Gpus)[0]; g.Address != nvidiaCard || !g.Present || !g.Reserved || g.Name == nil || *g.Name != "NVIDIA GPU (10de:2206)" ||
		g.Vendor == nil || *g.Vendor != codegen.VMGPUVendorNvidia {
		t.Fatalf("the card: %+v", g)
	}

	// both functions on one root port, the display function multifunction
	hostdevs := hostdevsOf(t, s, dom)
	if len(hostdevs) != 2 {
		t.Fatalf("hostdevs %v", hostdevs)
	}
	var buses []string
	for i, h := range hostdevs {
		m := guestAddressRE.FindStringSubmatch(h)
		if m == nil || hostOf(h) != nvidiaFunctions[i] || m[2] != fmt.Sprintf("0x%d", i) || (m[3] != "") != (i == 0) {
			t.Fatalf("hostdev %d: %s", i, h)
		}
		buses = append(buses, m[1])
	}
	if buses[0] != buses[1] {
		t.Fatalf("two ports for one card: %v", buses)
	}

	// a second card goes on a port of its own
	if _, err := s.SetGPUs(id, gpuIDs(nvidiaCard, amdCard)); err != nil {
		t.Fatal(err)
	}
	hostdevs = hostdevsOf(t, s, dom)
	if len(hostdevs) != 3 || hostOf(hostdevs[2]) != amdCard {
		t.Fatalf("hostdevs %v", hostdevs)
	}
	if m := guestAddressRE.FindStringSubmatch(hostdevs[2]); m == nil || m[1] == buses[0] || m[3] != "" {
		t.Fatalf("the second card shares the first one's port: %s", hostdevs[2])
	}

	// taken back: every function of the card, function 0 last, before anything is added
	c.calls = nil
	if _, err := s.SetGPUs(id, gpuIDs(amdCard)); err != nil {
		t.Fatal(err)
	}
	if want := []string{"detach 0000:01:00.1", "detach 0000:01:00.0"}; !slices.Equal(c.calls, want) {
		t.Fatalf("calls %v, want %v", c.calls, want)
	}
	if got := hostdevsOf(t, s, dom); len(got) != 1 || hostOf(got[0]) != amdCard {
		t.Fatalf("hostdevs %v", got)
	}

	// a function libvirt refuses: the card's functions given so far are taken back
	c.fail = map[string]error{"attach 0000:01:00.1": errors.New("refused")}
	if _, err := s.SetGPUs(id, gpuIDs(amdCard, nvidiaCard)); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("err %v", err)
	}
	if got := hostdevsOf(t, s, dom); len(got) != 1 || hostOf(got[0]) != amdCard {
		t.Fatalf("half a card left: %v", got)
	}

	vm, err = s.SetGPUs(id, gpuIDs())
	if err != nil {
		t.Fatal(err)
	}
	if len(*vm.Gpus) != 0 || len(hostdevsOf(t, s, dom)) != 0 {
		t.Fatalf("gpus %+v", vm.Gpus)
	}

	// the second card of a call refused: the first one given in it goes too
	c.fail = map[string]error{"attach " + amdCard: errors.New("refused")}
	if _, err := s.SetGPUs(id, gpuIDs(nvidiaCard, amdCard)); err == nil {
		t.Fatal("no error")
	}
	if got := hostdevsOf(t, s, dom); len(got) != 0 {
		t.Fatalf("a card of a failed call is left: %v", got)
	}

	// libvirt says yes to a detach and the card is still there: not a success
	c.fail = nil
	if _, err := s.SetGPUs(id, gpuIDs(amdCard)); err != nil {
		t.Fatal(err)
	}
	c.silent = true
	if _, err := s.SetGPUs(id, gpuIDs()); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "could not be taken out of the VM") {
		t.Fatalf("a detach that changed nothing: %v", err)
	}
}

func TestHoldsCard(t *testing.T) {
	for state, holds := range map[string]bool{
		libvirt.StateShutOff: false, libvirt.StateRunning: true, libvirt.StatePaused: true, libvirt.StateShuttingDown: true,
		libvirt.StateCrashed: true, libvirt.StateSuspended: true, libvirt.StateUnknown: true,
	} {
		if holdsCard(state) != holds {
			t.Errorf("%s holds the card: %v, want %v", state, !holds, holds)
		}
	}
}

// A VM CasaOS did not create may pass through any PCI device: it starts,
// pauses and comes back after a maintenance as before, and lists no card.
func TestDriverOutsideVMKeepsItsPassthrough(t *testing.T) {
	s, _ := gpuVMs(t, twoCards(), testDriverConn(t))
	oldStats, oldBoot := config.StatsInfo.Path, bootID
	config.StatsInfo.Path, bootID = t.TempDir(), func() string { return "boot-2" }
	t.Cleanup(func() { config.StatsInfo.Path, bootID = oldStats, oldBoot })
	_, id := gpuDomain(t, s, testVM{name: "gpu4-outside", uefi: true, ports: 4, functions: []string{"0000:03:00.0"}, hostdevManaged: true})

	vm, err := s.ChangeState(id, codegen.Start)
	if err != nil {
		t.Fatal(err)
	}
	if vm.Gpus == nil || len(*vm.Gpus) != 0 {
		t.Fatalf("gpus %+v", vm.Gpus)
	}
	for _, action := range []codegen.VMAction{codegen.Pause, codegen.Resume, codegen.ForceOff} {
		if _, err := s.ChangeState(id, action); err != nil {
			t.Fatalf("%s: %v", action, err)
		}
	}

	if err := writeRecord(maintenanceRecord{Running: []string{id.String()}, Boot: "boot-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ResumeMaintenance(); err != nil {
		t.Fatal(err)
	}
	if got := stateOf(t, s, id); got != libvirt.StateRunning {
		t.Fatalf("after the maintenance the VM is %s", got)
	}
}

// A definition that cannot be read starts the VM as before the cards existed.
func TestDriverStartWithoutDefinition(t *testing.T) {
	s, _ := gpuVMs(t, twoCards(), testDriverConn(t)) // the NVIDIA card is not reserved
	l, err := s.conn.Get()
	if err != nil {
		t.Fatal(err)
	}
	dom, id := gpuDomain(t, s, testVM{name: "gpu4-unread", managed: true, uefi: true, ports: 4, functions: nvidiaFunctions})
	d, err := definition(l, dom)
	if err != nil {
		t.Fatal(err)
	}

	if err := s.startDefined(l, dom, d, nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("read: %v, want the check's refusal", err)
	}
	if err := s.startDefined(l, dom, libvirt.Domain{}, errors.New("cannot read")); err != nil {
		t.Fatalf("unread: %v, want libvirt's answer, here none", err)
	}
	if got := stateOf(t, s, id); got != libvirt.StateRunning {
		t.Fatalf("the VM is %s", got)
	}
}

func TestDriverCheckGPUsBlocksStart(t *testing.T) {
	s, _ := gpuVMs(t, twoCards(), testDriverConn(t)) // the NVIDIA card on its host driver
	oldStats, oldBoot := config.StatsInfo.Path, bootID
	config.StatsInfo.Path, bootID = t.TempDir(), func() string { return "boot-2" }
	t.Cleanup(func() { config.StatsInfo.Path, bootID = oldStats, oldBoot })

	_, id := gpuDomain(t, s, testVM{name: "gpu4-start", managed: true, uefi: true, ports: 4, functions: nvidiaFunctions})
	_, gone := gpuDomain(t, s, testVM{name: "gpu4-gone", managed: true, uefi: true, ports: 4, functions: []string{"0000:07:00.0"}})

	starts := map[string]func(uuid.UUID) error{
		"start": func(id uuid.UUID) error { _, err := s.ChangeState(id, codegen.Start); return err },
		"maintenance resume": func(id uuid.UUID) error {
			if err := writeRecord(maintenanceRecord{Running: []string{id.String()}, Boot: "boot-1"}); err != nil {
				t.Fatal(err)
			}
			defer os.Remove(maintenanceFile())
			_, err := s.ResumeMaintenance()
			return err
		},
	}
	refused := func(why string, vm uuid.UUID) {
		t.Helper()
		for name, start := range starts {
			if err := start(vm); !errors.Is(err, ErrConflict) {
				t.Errorf("%s, %s: %v", why, name, err)
			}
			if got := stateOf(t, s, vm); got != libvirt.StateShutOff {
				t.Fatalf("%s, %s: the VM is %s", why, name, got)
			}
		}
	}

	refused("not reserved", id)
	if _, err := s.ChangeState(id, codegen.Start); err == nil || !strings.Contains(err.Error(), "not reserved") {
		t.Errorf("not reserved: %v", err)
	}
	refused("not in the box", gone)
	if _, err := s.ChangeState(gone, codegen.Start); err == nil || !strings.Contains(err.Error(), "its graphics card is not in this box") {
		t.Errorf("not in the box: %v", err)
	}

	if _, err := s.ReserveGPU(nvidiaCard, true); err != nil {
		t.Fatal(err)
	}

	// another VM runs with the card: named
	holderVM(t, s, true)
	refused("in a running VM", id)
	if _, err := s.ChangeState(id, codegen.Start); err == nil || !strings.Contains(err.Error(), "GPU holder") {
		t.Errorf("in a running VM: %v", err)
	}

	l, err := s.conn.Get()
	if err != nil {
		t.Fatal(err)
	}
	holder, err := l.DomainLookupByName("gpu-holder")
	if err != nil {
		t.Fatal(err)
	}
	// paused, it holds the card all the same
	if err := l.DomainSuspend(holder); err != nil {
		t.Fatal(err)
	}
	refused("in a paused VM", id)
	if err := l.DomainDestroy(holder); err != nil {
		t.Fatal(err)
	}

	for name, start := range starts {
		if err := start(id); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := stateOf(t, s, id); got != libvirt.StateRunning {
			t.Fatalf("%s: the VM is %s", name, got)
		}
		if _, err := s.ChangeState(id, codegen.ForceOff); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDriverPauseRefusedWithACard(t *testing.T) {
	s, _ := reservedThreeCards(t)
	_, id := gpuDomain(t, s, testVM{name: "gpu4-pause", managed: true, uefi: true, ports: 4, functions: nvidiaFunctions, run: true})

	if _, err := s.ChangeState(id, codegen.Pause); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "not with a graphics card: turn the VM off first") {
		t.Fatalf("pause: %v", err)
	}
	if got := stateOf(t, s, id); got != libvirt.StateRunning {
		t.Fatalf("the VM is %s", got)
	}
}

func TestDriverAutostartCatchUp(t *testing.T) {
	files := threeCards() // both cards on their host drivers, as after the host's boot
	s, d := gpuVMs(t, files, testDriverConn(t))
	writeEntries(t, s, reservedGPU{Address: nvidiaCard, VendorID: "10de", DeviceID: "2206"}, reservedGPU{Address: amdCard, VendorID: "1002", DeviceID: "73bf"})
	oldStats := config.StatsInfo.Path
	config.StatsInfo.Path = t.TempDir()
	t.Cleanup(func() { config.StatsInfo.Path = oldStats })

	_, started := gpuDomain(t, s, testVM{name: "gpu4-auto", managed: true, uefi: true, ports: 4, functions: nvidiaFunctions, autostart: true})
	_, manual := gpuDomain(t, s, testVM{name: "gpu4-manual", managed: true, uefi: true, ports: 4, functions: nvidiaFunctions})
	_, foreign := gpuDomain(t, s, testVM{name: "gpu4-foreign-auto", uefi: true, ports: 4, functions: []string{amdCard}, autostart: true})
	_, maintained := gpuDomain(t, s, testVM{name: "gpu4-maintained", managed: true, uefi: true, ports: 4, functions: []string{amdCard}, autostart: true})
	_, plain := gpuDomain(t, s, testVM{name: "gpu4-plain", managed: true, uefi: true, ports: 4, autostart: true})
	_, held := gpuDomain(t, s, testVM{name: "gpu4-held", managed: true, uefi: true, ports: 4, functions: []string{amdCard}, autostart: true})
	gpuDomain(t, s, testVM{name: "gpu4-amd-holder", uefi: true, ports: 4, functions: []string{amdCard}, run: true})
	// the maintenance shut this one down on purpose: its resume starts it
	if err := writeRecord(maintenanceRecord{Running: []string{maintained.String()}, Boot: "boot-1"}); err != nil {
		t.Fatal(err)
	}

	s.ResumeReservations()

	if len(d.recorded()) != 3 {
		t.Fatalf("calls %v", d.recorded())
	}
	for id, want := range map[uuid.UUID]string{started: libvirt.StateRunning, manual: libvirt.StateShutOff, foreign: libvirt.StateShutOff, maintained: libvirt.StateShutOff, plain: libvirt.StateShutOff, held: libvirt.StateShutOff} {
		if got := stateOf(t, s, id); got != want {
			t.Errorf("%s is %s, want %s", id, got, want)
		}
	}

	// a restart of the service, the cards already handed over: a VM its owner shut down stays off
	if _, err := s.ChangeState(started, codegen.ForceOff); err != nil {
		t.Fatal(err)
	}
	s.ResumeReservations()
	if got := stateOf(t, s, started); got != libvirt.StateShutOff {
		t.Fatalf("started again by a restart of the service: %s", got)
	}

	// while the machine gets ready for an upgrade, nothing is started
	if err := os.Remove(maintenanceFile()); err != nil {
		t.Fatal(err)
	}
	s.maint.state = MaintenancePreparing
	t.Cleanup(func() { s.maint.state = "" })
	s.startAfterReservations([]string{nvidiaCard, amdCard})
	if got := stateOf(t, s, started); got != libvirt.StateShutOff {
		t.Fatalf("started during a maintenance: %s", got)
	}
}

func TestDriverReleaseTimeoutSaysTakeBack(t *testing.T) {
	s, d := reservedTwoCards(t, testDriverConn(t))
	s.detachLimit = 20 * time.Millisecond
	unblock := d.blockOn(t, "reattach pci_0000_01_00_0")

	_, err := s.ReserveGPU(nvidiaCard, false)
	if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "the box did not take back the card in 20ms") {
		t.Fatalf("err %v", err)
	}
	oneLine(t, err)

	unblock()
	waitSettled(t, s, nvidiaCard)
	for _, f := range nvidiaFunctions {
		if got := driverOf(t, s, f); got != "host" {
			t.Fatalf("%s is on %s", f, got)
		}
	}
}

// A device the owner added by hand (managed="yes") to a VM CasaOS created is
// not a graphics card: the VM starts, pauses and comes back after a
// maintenance, lists no card, and keeps the device when its cards are set.
// Held by hand, a card still blocks giving it away.
func TestDriverHandAddedDeviceIsNotACard(t *testing.T) {
	s, _ := reservedThreeCards(t)
	oldStats, oldBoot := config.StatsInfo.Path, bootID
	config.StatsInfo.Path, bootID = t.TempDir(), func() string { return "boot-2" }
	t.Cleanup(func() { config.StatsInfo.Path, bootID = oldStats, oldBoot })
	dom, id := gpuDomain(t, s, testVM{name: "gpu5-hand", managed: true, uefi: true, ports: 4, functions: []string{"0000:03:00.0"}, hostdevManaged: true})

	vm, err := s.ChangeState(id, codegen.Start)
	if err != nil {
		t.Fatal(err)
	}
	if vm.Gpus == nil || len(*vm.Gpus) != 0 {
		t.Fatalf("gpus %+v", vm.Gpus)
	}
	for _, action := range []codegen.VMAction{codegen.Pause, codegen.Resume, codegen.ForceOff} {
		if _, err := s.ChangeState(id, action); err != nil {
			t.Fatalf("%s: %v", action, err)
		}
	}
	if err := writeRecord(maintenanceRecord{Running: []string{id.String()}, Boot: "boot-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ResumeMaintenance(); err != nil {
		t.Fatal(err)
	}
	if got := stateOf(t, s, id); got != libvirt.StateRunning {
		t.Fatalf("after the maintenance the VM is %s", got)
	}
	if _, err := s.ChangeState(id, codegen.ForceOff); err != nil {
		t.Fatal(err)
	}

	if _, err := s.SetGPUs(id, gpuIDs()); err != nil {
		t.Fatal(err)
	}
	if got := hostdevsOf(t, s, dom); len(got) != 1 || hostOf(got[0]) != "0000:03:00.0" {
		t.Fatalf("the hand-added device is gone: %v", got)
	}

	// a reserved card held by hand in another VM that runs: not given back, not given to another VM
	gpuDomain(t, s, testVM{name: "gpu5-hand-card", managed: true, uefi: true, ports: 4, functions: nvidiaFunctions, hostdevManaged: true, run: true})
	if _, err := s.ReserveGPU(nvidiaCard, false); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "gpu5-hand-card") {
		t.Fatalf("give-back of a card held by hand: %v", err)
	}
	if _, err := s.SetGPUs(id, gpuIDs(nvidiaCard)); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "gpu5-hand-card") {
		t.Fatalf("a card held by hand given to another VM: %v", err)
	}
}

// The boot catch-up does not hold the maintenance lock while it starts a VM:
// another VM starts meanwhile.
func TestDriverCatchUpDoesNotHoldStarts(t *testing.T) {
	s, _ := reservedTwoCards(t, testDriverConn(t))
	oldStats := config.StatsInfo.Path
	config.StatsInfo.Path = t.TempDir()
	t.Cleanup(func() { config.StatsInfo.Path = oldStats })
	_, auto := gpuDomain(t, s, testVM{name: "gpu5-catchup", managed: true, uefi: true, ports: 4, functions: nvidiaFunctions, autostart: true})
	_, plain := gpuDomain(t, s, testVM{name: "gpu5-plain", managed: true, uefi: true, ports: 4})

	// gpuMu held here: the catch-up's start of the VM with a card waits, as a slow start would
	s.gpuMu.Lock()
	done := make(chan struct{})
	go func() { s.startAfterReservations([]string{nvidiaCard}); close(done) }()
	time.Sleep(300 * time.Millisecond) // the catch-up reaches its start

	started := make(chan error, 1)
	go func() { _, err := s.ChangeState(plain, codegen.Start); started <- err }()
	select {
	case err := <-started:
		s.gpuMu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		s.gpuMu.Unlock()
		t.Fatal("a start without a card waits for the catch-up")
	}

	<-done
	for _, id := range []uuid.UUID{auto, plain} {
		if got := stateOf(t, s, id); got != libvirt.StateRunning {
			t.Fatalf("%s is %s", id, got)
		}
	}
}

// A VM left with a part of a card (function 1, its function 0 gone) holds the
// card: it lists it, does not start while it is not reserved, and setting its
// cards takes the leftover out.
func TestDriverPartOfACard(t *testing.T) {
	s, _ := gpuVMs(t, twoCards(), testDriverConn(t)) // not reserved
	dom, id := gpuDomain(t, s, testVM{name: "gpu5-part", managed: true, uefi: true, ports: 4, functions: []string{"0000:01:00.1"}})

	vm, err := s.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if vm.Gpus == nil || len(*vm.Gpus) != 1 || (*vm.Gpus)[0].Address != nvidiaCard {
		t.Fatalf("gpus %+v", vm.Gpus)
	}
	if _, err := s.ChangeState(id, codegen.Start); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "not reserved") {
		t.Fatalf("start: %v", err)
	}
	if _, err := s.SetGPUs(id, gpuIDs()); err != nil {
		t.Fatal(err)
	}
	if got := hostdevsOf(t, s, dom); len(got) != 0 {
		t.Fatalf("the leftover stays: %v", got)
	}
}

// Asked for a card it holds a part of, the VM gets it whole.
func TestDriverPartOfACardGivenWhole(t *testing.T) {
	s, c := reservedThreeCards(t)
	dom, id := gpuDomain(t, s, testVM{name: "gpu5-part-whole", managed: true, uefi: true, ports: 4, functions: []string{"0000:01:00.1"}})

	if _, err := s.SetGPUs(id, gpuIDs(nvidiaCard)); err != nil {
		t.Fatal(err)
	}
	if want := []string{"detach 0000:01:00.1", "attach 0000:01:00.0", "attach 0000:01:00.1"}; !slices.Equal(c.calls, want) {
		t.Fatalf("calls %v, want %v", c.calls, want)
	}
	got := hostdevsOf(t, s, dom)
	if len(got) != 2 || hostOf(got[0]) != nvidiaCard || hostOf(got[1]) != "0000:01:00.1" {
		t.Fatalf("hostdevs %v", got)
	}
}

// A take-back that fails halfway leaves function 0: the VM still holds the
// card, and the next call finishes it.
func TestDriverTakeBackFailsHalfway(t *testing.T) {
	s, c := reservedThreeCards(t)
	dom, id := gpuDomain(t, s, testVM{name: "gpu5-halfway", managed: true, uefi: true, ports: 4, functions: nvidiaFunctions})

	c.fail = map[string]error{"detach 0000:01:00.0": errors.New("stuck")}
	if _, err := s.SetGPUs(id, gpuIDs()); err == nil || !strings.Contains(err.Error(), "stuck") {
		t.Fatalf("err %v", err)
	}
	if got := hostdevsOf(t, s, dom); len(got) != 1 || hostOf(got[0]) != nvidiaCard {
		t.Fatalf("hostdevs %v", got)
	}
	if vm, err := s.Get(id); err != nil || len(*vm.Gpus) != 1 || (*vm.Gpus)[0].Address != nvidiaCard {
		t.Fatalf("the VM no longer holds the card: %+v %v", vm.Gpus, err)
	}

	c.fail = nil
	if _, err := s.SetGPUs(id, gpuIDs()); err != nil {
		t.Fatal(err)
	}
	if got := hostdevsOf(t, s, dom); len(got) != 0 {
		t.Fatalf("hostdevs %v", got)
	}
}

// A rollback that fails is in the answer, not only in the log.
func TestDriverFailedRollbackIsAnswered(t *testing.T) {
	s, c := reservedThreeCards(t)
	dom, id := gpuDomain(t, s, testVM{name: "gpu5-rollback", managed: true, uefi: true, ports: 4})

	c.fail = map[string]error{"attach 0000:01:00.1": errors.New("refused"), "detach 0000:01:00.0": errors.New("stuck")}
	_, err := s.SetGPUs(id, gpuIDs(nvidiaCard))
	if err == nil || !strings.Contains(err.Error(), "refused") || !strings.Contains(err.Error(), "could not be taken back whole: stuck") || strings.Contains(err.Error(), "\n") {
		t.Fatalf("err %v", err)
	}
	if got := hostdevsOf(t, s, dom); len(got) != 1 || hostOf(got[0]) != nvidiaCard {
		t.Fatalf("hostdevs %v", got)
	}

	// the second card of a call refused, the first one's take-back too
	c.fail = map[string]error{"detach 0000:01:00.0": errors.New("stuck")}
	if _, err := s.SetGPUs(id, gpuIDs()); err == nil {
		t.Fatal("the leftover went with a failing detach")
	}
	c.fail = nil
	if _, err := s.SetGPUs(id, gpuIDs()); err != nil {
		t.Fatal(err)
	}
	c.fail = map[string]error{"attach " + amdCard: errors.New("refused"), "detach 0000:01:00.0": errors.New("stuck")}
	if _, err := s.SetGPUs(id, gpuIDs(nvidiaCard, amdCard)); err == nil || !strings.Contains(err.Error(), "refused") || !strings.Contains(err.Error(), "stuck") {
		t.Fatalf("err %v", err)
	}
}
