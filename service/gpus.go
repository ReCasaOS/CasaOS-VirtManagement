package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/ReCasaOS/CasaOS-VirtManagement/codegen"
	"github.com/ReCasaOS/CasaOS-VirtManagement/pkg/hostpci"
	"github.com/ReCasaOS/CasaOS-VirtManagement/pkg/libvirt"
	golibvirt "github.com/digitalocean/go-libvirt"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

const (
	// GPUStateFile is the cards reserved for VMs, with their ids to tell another card at the same address.
	GPUStateFile = "/var/lib/casaos/virt-management/reserved-gpus.json"
	// GPUAppsFile tells AppManagement which cards its apps no longer get: one address per line.
	GPUAppsFile = "/var/lib/casaos/gpu-reserved"

	vfioDriver = "vfio-pci"
	notHere    = "not in this box now"
)

// gpuSupported: cards are given to VMs on amd64 only for now (nothing measured on arm64).
var gpuSupported = runtime.GOARCH == "amd64"

// nodeDevices is what the service asks libvirt of a host device; a test double replaces it.
type nodeDevices interface {
	Detach(name string) error   // NodeDeviceLookupByName + NodeDeviceDetachFlags(driver "vfio")
	Reattach(name string) error // NodeDeviceLookupByName + NodeDeviceReAttach
}

// libvirtNodeDevices is nodeDevices on the live libvirt connection.
type libvirtNodeDevices struct{ conn *libvirt.Conn }

func (n libvirtNodeDevices) Detach(name string) error {
	l, err := n.conn.Get()
	if err != nil {
		return err
	}
	if _, err := l.NodeDeviceLookupByName(name); err != nil {
		return err
	}
	return l.NodeDeviceDetachFlags(name, golibvirt.OptString{"vfio"}, 0)
}

func (n libvirtNodeDevices) Reattach(name string) error {
	l, err := n.conn.Get()
	if err != nil {
		return err
	}
	if _, err := l.NodeDeviceLookupByName(name); err != nil {
		return err
	}
	return l.NodeDeviceReAttach(name)
}

// reservedGPU is an entry of the state file.
type reservedGPU struct {
	Address  string `json:"address"`
	VendorID string `json:"vendor_id"`
	DeviceID string `json:"device_id"`
}

// gpuMarks is what the service knows of a card beyond /sys and the files, by
// card address: a detach libvirt has not answered yet, and why a reserved card
// was not handed over at start. Its own lock: a detach that answers late
// clears its mark while another call holds gpuMu.
type gpuMarks struct {
	mu        sync.Mutex
	uncertain map[string]bool
	pending   map[string]string
}

func (m *gpuMarks) set(address string, uncertain *bool, pending *string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.uncertain == nil {
		m.uncertain, m.pending = map[string]bool{}, map[string]string{}
	}
	if uncertain != nil {
		m.uncertain[address] = *uncertain
	}
	if pending != nil {
		m.pending[address] = *pending
	}
}

func (m *gpuMarks) get(address string) (uncertain bool, pending string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.uncertain[address], m.pending[address]
}

var blockerSentences = map[string]string{
	"iommu_off":    "the box's IOMMU is off, or does not isolate this card: turn on VT-d or AMD-Vi in the BIOS",
	"group_shared": "the card shares its IOMMU group with other devices, so it cannot be given to a VM alone",
	"only_card":    "the box would have no graphics card left for itself",
}

// reservedInFact: every function of the card is on vfio-pci.
func reservedInFact(c hostpci.Card) bool {
	return !slices.ContainsFunc(c.Functions, func(f hostpci.Function) bool { return f.Driver != vfioDriver })
}

// cardAt is the index of the card at address, -1 if there is none.
func cardAt(cards []hostpci.Card, address string) int {
	return slices.IndexFunc(cards, func(c hostpci.Card) bool { return c.Address == address })
}

// here: the card the entry reserved is at its address.
func (e reservedGPU) here(cards []hostpci.Card) bool {
	i := cardAt(cards, e.Address)
	return i >= 0 && cards[i].VendorID == e.VendorID && cards[i].DeviceID == e.DeviceID
}

// movedTo is the index of the one card with the entry's ids at another
// address, itself not in the file; -1 when there is none, or several.
func (e reservedGPU) movedTo(cards []hostpci.Card, entries []reservedGPU) int {
	found := -1
	for i, c := range cards {
		if c.Address == e.Address || c.VendorID != e.VendorID || c.DeviceID != e.DeviceID ||
			slices.ContainsFunc(entries, func(o reservedGPU) bool { return o.Address == c.Address }) {
			continue
		}
		if found >= 0 {
			return -1
		}
		found = i
	}
	return found
}

// isReserved: an entry of the file reserved this very card.
func isReserved(c hostpci.Card, cards []hostpci.Card, entries []reservedGPU) bool {
	return slices.ContainsFunc(entries, func(e reservedGPU) bool { return e.Address == c.Address && e.here(cards) })
}

// blockerOf is c's blocker, counting as the host's own cards c itself and the
// other cards neither reserved nor on vfio-pci: the box keeps one card for itself.
func blockerOf(c hostpci.Card, cards []hostpci.Card, iommu bool, entries []reservedGPU) string {
	n := 1
	for _, o := range cards {
		if o.Address != c.Address && !isReserved(o, cards, entries) && !reservedInFact(o) {
			n++
		}
	}
	return c.Blocker(iommu, n)
}

// gpuOwners maps a card's host address to the VM whose definition has it,
// among all domains; except (uuid.Nil: none) is left out. A card in several
// definitions goes to an active one.
func gpuOwners(l *golibvirt.Libvirt, except uuid.UUID) map[string]usbOwner {
	owners, _ := listGPUOwners(l, except)
	return owners
}

// listGPUOwners is gpuOwners with the error of listing the domains: a release
// must not take an unanswered list for "no VM has the card".
func listGPUOwners(l *golibvirt.Libvirt, except uuid.UUID) (map[string]usbOwner, error) {
	owners := map[string]usbOwner{}

	domains, _, err := l.ConnectListAllDomains(1, 0)
	if err != nil {
		return owners, err
	}

	for _, dom := range domains {
		if uuid.UUID(dom.UUID) == except {
			continue
		}

		desc, err := l.DomainGetXMLDesc(dom, golibvirt.DomainXMLInactive)
		if err != nil {
			continue
		}

		d, err := libvirt.ParseDomainXML(desc)
		if err != nil {
			continue
		}

		for _, g := range d.GPUs {
			if _, taken := owners[g.Address]; taken {
				if active, err := l.DomainIsActive(dom); err != nil || active == 0 {
					continue
				}
			}
			owners[g.Address] = usbOwner{id: uuid.UUID(dom.UUID), title: titleOf(d)}
		}
	}

	return owners, nil
}

// readGPUState reads the state file: none when it is missing, an error when it
// cannot be read or parsed. Entries whose address is not a PCI address are dropped.
func (s *VMs) readGPUState() ([]reservedGPU, error) {
	data, err := os.ReadFile(s.gpuStateFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	var entries []reservedGPU
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, err
	}

	return slices.DeleteFunc(entries, func(e reservedGPU) bool { return !hostpci.ValidAddress(e.Address) }), nil
}

// reservedGPUs reads the state file; a missing or broken one reserves nothing.
func (s *VMs) reservedGPUs() []reservedGPU {
	entries, err := s.readGPUState()
	if err != nil {
		logger.Error("the reserved graphics cards file cannot be read, no card is reserved", zap.String("path", s.gpuStateFile), zap.Error(err))
	}
	return entries
}

// changeableGPUState is the state file for a reservation or a release, which
// refuse to overwrite a file they cannot read.
func (s *VMs) changeableGPUState() ([]reservedGPU, error) {
	entries, err := s.readGPUState()
	if err != nil {
		return nil, fmt.Errorf("%w: the reserved graphics cards file %s cannot be read (%v); nothing is changed", ErrConflict, s.gpuStateFile, err)
	}
	return entries, nil
}

// writeGPUFiles rewrites the state file and the apps' file, each whole or not
// at all. The apps' file lists the reserved cards that are where they were
// reserved: apps do not lose a card nobody took.
func (s *VMs) writeGPUFiles(entries []reservedGPU, cards []hostpci.Card) error {
	data, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	var lines strings.Builder
	for _, e := range entries {
		if e.here(cards) {
			lines.WriteString(e.Address + "\n")
		}
	}

	if err := writeFileAtomic(s.gpuStateFile, data); err != nil {
		return err
	}
	return writeFileAtomic(s.gpuAppsFile, []byte(lines.String()))
}

// saveGPUs writes next; when one of the files fails, both are written back
// with prev, so that they never disagree.
func (s *VMs) saveGPUs(prev, next []reservedGPU, cards []hostpci.Card) error {
	err := s.writeGPUFiles(next, cards)
	if err != nil {
		if back := s.writeGPUFiles(prev, cards); back != nil {
			logger.Error("error when writing the reserved graphics cards back", zap.Error(back))
		}
	}
	return err
}

// writeFileAtomic writes path, readable by all, through a temp file in its
// folder (created if missing): a reader sees the old file or the new one.
func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(0o644)
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}

// HostGPUs lists the host's graphics cards, and the reserved ones that are not
// where they were reserved. Without libvirt, no card names its VM.
func (s *VMs) HostGPUs() (codegen.HostGPUs, error) {
	out := codegen.HostGPUs{Supported: gpuSupported, Cards: []codegen.HostGPU{}}
	cards, iommu := hostpci.List(s.sysPCI, s.sysIOMMU)
	out.Iommu = iommu
	if !gpuSupported {
		return out, nil
	}

	owners := map[string]usbOwner{}
	if l, err := s.conn.Get(); err == nil {
		owners = gpuOwners(l, uuid.Nil)
	}
	entries := s.reservedGPUs()

	describe := func(c hostpci.Card) codegen.HostGPU {
		g := codegen.HostGPU{Address: c.Address, Vendor: codegen.HostGPUVendor(c.Vendor), Name: c.Name, Group: c.Group,
			BootDisplay: c.BootDisplay, Functions: pciFunctions(c.Functions), Strangers: pciFunctions(c.Strangers)}
		if c.Driver != "" {
			g.Driver = &c.Driver
		}
		return g
	}

	for _, c := range cards {
		g := describe(c)
		if b := blockerOf(c, cards, iommu, entries); b != "" {
			blocker := codegen.HostGPUBlocker(b)
			g.Blocker = &blocker
		}
		g.Reserved = isReserved(c, cards, entries)
		uncertain, pending := s.gpuMarks.get(c.Address)
		if uncertain {
			g.Uncertain = ptrTo(true)
		}
		if pending != "" && g.Reserved && !reservedInFact(c) {
			g.Pending = &pending
		}
		if o, ok := owners[c.Address]; ok {
			g.VmId, g.VmTitle = &o.id, &o.title
		}
		out.Cards = append(out.Cards, g)
	}

	// reserved, and the card is not at that address now: it moved, or it is gone
	for _, e := range entries {
		if e.here(cards) {
			continue
		}
		g := codegen.HostGPU{Address: e.Address, Vendor: "other", Name: fmt.Sprintf("GPU (%s:%s)", e.VendorID, e.DeviceID), Group: -1,
			Functions: []codegen.HostPCIFunction{}, Strangers: []codegen.HostPCIFunction{}, Pending: ptrTo(notHere)}
		if i := e.movedTo(cards, entries); i >= 0 {
			g = describe(cards[i])
			g.Address, g.Moved = e.Address, ptrTo(true)
		}
		g.Reserved = true
		if o, ok := owners[e.Address]; ok {
			g.VmId, g.VmTitle = &o.id, &o.title
		}
		out.Cards = append(out.Cards, g)
	}

	return out, nil
}

func pciFunctions(fs []hostpci.Function) []codegen.HostPCIFunction {
	out := make([]codegen.HostPCIFunction, 0, len(fs))
	for _, f := range fs {
		p := codegen.HostPCIFunction{Address: f.Address, Class: f.Class}
		if f.Driver != "" {
			p.Driver = ptrTo(f.Driver)
		}
		out = append(out, p)
	}
	return out
}

func ptrTo[T any](v T) *T { return &v }

// ReserveGPU reserves the card at address for VMs, or gives it back to the
// box, and answers the cards as they are afterwards.
func (s *VMs) ReserveGPU(address string, reserved bool) (codegen.HostGPUs, error) {
	if !gpuSupported {
		return codegen.HostGPUs{}, fmt.Errorf("%w: graphics cards cannot be given to VMs on this machine", ErrInvalid)
	}
	if !hostpci.ValidAddress(address) {
		return codegen.HostGPUs{}, fmt.Errorf("%w: %q is not a PCI address", ErrInvalid, address)
	}

	s.gpuMu.Lock()
	change := s.releaseGPU
	if reserved {
		change = s.reserveGPU
	}
	err := change(address)
	s.gpuMu.Unlock()
	if err != nil {
		return codegen.HostGPUs{}, err
	}

	return s.HostGPUs()
}

var errUncertain = fmt.Errorf("%w: libvirt has not answered about this card yet", ErrConflict)

func (s *VMs) reserveGPU(address string) error {
	entries, err := s.changeableGPUState()
	if err != nil {
		return err
	}
	cards, iommu := hostpci.List(s.sysPCI, s.sysIOMMU)
	i := cardAt(cards, address)
	if i < 0 {
		return fmt.Errorf("%w: this box has no graphics card at %s", ErrInvalid, address)
	}
	card := cards[i]

	if uncertain, _ := s.gpuMarks.get(address); uncertain {
		return errUncertain
	}
	if isReserved(card, cards, entries) && reservedInFact(card) {
		return nil
	}
	if b := blockerOf(card, cards, iommu, entries); b != "" {
		return fmt.Errorf("%w: %s", ErrConflict, blockerSentences[b])
	}

	moved, err := s.detachCard(card)
	if err != nil {
		return err
	}

	next := slices.DeleteFunc(slices.Clone(entries), func(e reservedGPU) bool { return e.Address == address })
	next = append(next, reservedGPU{Address: address, VendorID: card.VendorID, DeviceID: card.DeviceID})
	if err := s.saveGPUs(entries, next, cards); err != nil {
		if back := s.giveBack(address, moved); back != nil {
			logger.Error("error when giving a graphics card back after a failed write", zap.Error(back))
		}
		return err
	}

	s.gpuMarks.set(address, nil, ptrTo(""))
	logger.Info("reserved a graphics card for VMs", zap.String("address", address), zap.String("name", card.Name))

	return nil
}

// callAsync runs a libvirt call on its own: it cannot be cancelled, so a caller
// waits detachLimit at most and leaves the rest to whoever reads the channel.
func callAsync(call func(string) error, function string) <-chan error {
	done := make(chan error, 1)
	go func() { done <- call(hostpci.NodeDeviceName(function)) }()
	return done
}

// tooLong is the refusal when libvirt has not answered in time.
func (s *VMs) tooLong() error {
	limit := s.detachLimit.String()
	if s.detachLimit%time.Second == 0 {
		limit = fmt.Sprintf("%d seconds", int(s.detachLimit/time.Second))
	}
	return fmt.Errorf("%w: the box did not let go of the card in %s", ErrConflict, limit)
}

// detachCard hands every function of the card not on vfio-pci yet to it, in
// order, and says which it moved. On a failure the functions this call moved
// are given back. Success is read from /sys afterwards, not from libvirt's
// answers alone. A detach that does not answer in time leaves the card
// uncertain, and its give-back to a goroutine that waits for libvirt: gpuMu is
// never held past the limit.
func (s *VMs) detachCard(card hostpci.Card) ([]hostpci.Function, error) {
	var moved []hostpci.Function
	for _, f := range card.Functions {
		if f.Driver == vfioDriver {
			continue
		}

		done := callAsync(s.nodeDevs.Detach, f.Address)
		select {
		case err := <-done:
			if err != nil {
				err = fmt.Errorf("%w: libvirt could not take %s from the box: %v", ErrConflict, f.Address, err)
				return nil, errors.Join(err, s.giveBack(card.Address, moved))
			}
			moved = append(moved, f)
		case <-time.After(s.detachLimit):
			s.gpuMarks.set(card.Address, ptrTo(true), nil)
			back := slices.Clone(moved)
			go func() {
				if err := <-done; err == nil {
					back = append([]hostpci.Function{f}, back...) // the late one first, then the ones before it
				}
				s.giveBackNow(back)
				s.gpuMarks.set(card.Address, ptrTo(false), nil)
				logger.Info("libvirt answered late about a graphics card, it is back with the box", zap.String("address", card.Address))
			}()
			logger.Error("libvirt did not answer about a graphics card in time", zap.String("function", f.Address), zap.Duration("limit", s.detachLimit))
			return nil, s.tooLong()
		}
	}

	cards, _ := hostpci.List(s.sysPCI, s.sysIOMMU)
	if i := cardAt(cards, card.Address); i < 0 || !reservedInFact(cards[i]) {
		err := fmt.Errorf("%w: libvirt took the card, but not every function of it is on %s", ErrConflict, vfioDriver)
		return nil, errors.Join(err, s.giveBack(card.Address, moved))
	}

	return moved, nil
}

// giveBack re-attaches functions in order, each waited for detachLimit at
// most, and joins what libvirt refuses. A re-attach that does not answer in
// time leaves the card uncertain, and the rest to a goroutine that waits for it.
func (s *VMs) giveBack(card string, functions []hostpci.Function) error {
	var errs []error
	for i, f := range functions {
		done := callAsync(s.nodeDevs.Reattach, f.Address)
		select {
		case err := <-done:
			if err != nil {
				errs = append(errs, fmt.Errorf("libvirt could not give %s back to the box: %v", f.Address, err))
			}
		case <-time.After(s.detachLimit):
			s.gpuMarks.set(card, ptrTo(true), nil)
			rest := functions[i+1:]
			go func() {
				<-done
				s.giveBackNow(rest)
				s.gpuMarks.set(card, ptrTo(false), nil)
			}()
			return errors.Join(append(errs, s.tooLong())...)
		}
	}
	return errors.Join(errs...)
}

// giveBackNow re-attaches functions waiting as long as libvirt takes, logging
// what it refuses: only from a goroutine that holds no lock.
func (s *VMs) giveBackNow(functions []hostpci.Function) {
	for _, f := range functions {
		if err := s.nodeDevs.Reattach(hostpci.NodeDeviceName(f.Address)); err != nil {
			logger.Error("error when giving a graphics card's function back to the box", zap.String("function", f.Address), zap.Error(err))
		}
	}
}

func (s *VMs) releaseGPU(address string) error {
	l, err := s.conn.Get()
	if err != nil {
		return err
	}
	entries, err := s.changeableGPUState()
	if err != nil {
		return err
	}

	cards, _ := hostpci.List(s.sysPCI, s.sysIOMMU)
	e := slices.IndexFunc(entries, func(e reservedGPU) bool { return e.Address == address })
	i := cardAt(cards, address)
	if e < 0 && i < 0 {
		return fmt.Errorf("%w: this box has no graphics card at %s", ErrInvalid, address)
	}
	if uncertain, _ := s.gpuMarks.get(address); uncertain {
		return errUncertain
	}

	owners, err := listGPUOwners(l, uuid.Nil)
	if err != nil {
		return err
	}
	if o, ok := owners[address]; ok {
		dom, err := l.DomainLookupByUUID(golibvirt.UUID(o.id))
		if err != nil {
			return err
		}
		state, err := s.state(l, dom)
		if err != nil {
			return err
		}
		if state == libvirt.StateRunning || state == libvirt.StatePaused {
			return fmt.Errorf("%w: %s is using the card; shut it down first", ErrConflict, o.title)
		}
	}

	// the card to give back: the one reserved there, or one on vfio-pci that is not in the file;
	// a reserved card that moved or is gone is only forgotten
	var back []hostpci.Function
	if i >= 0 && (e < 0 || entries[e].here(cards)) {
		for _, f := range cards[i].Functions {
			if f.Driver == vfioDriver {
				back = append(back, f)
			}
		}
	}

	next := slices.DeleteFunc(slices.Clone(entries), func(e reservedGPU) bool { return e.Address == address })
	if err := s.saveGPUs(entries, next, cards); err != nil {
		return err
	}
	s.gpuMarks.set(address, nil, ptrTo(""))

	if err := s.giveBack(address, back); err != nil {
		return fmt.Errorf("%w: %w", ErrConflict, err)
	}
	logger.Info("gave a graphics card back to the box", zap.String("address", address))

	return nil
}

// ResumeReservations hands the reserved cards to vfio-pci again at service
// start. A card it cannot take is listed with why; a card that moved or is
// gone is not taken, and left out of the apps' file. It never fails the start.
func (s *VMs) ResumeReservations() {
	if !gpuSupported {
		return
	}

	s.gpuMu.Lock()
	defer s.gpuMu.Unlock()

	entries := s.reservedGPUs()
	if len(entries) == 0 {
		return
	}

	cards, iommu := hostpci.List(s.sysPCI, s.sysIOMMU)
	for _, e := range entries {
		if !e.here(cards) {
			logger.Error("a reserved graphics card is not where it was reserved, it is not taken", zap.String("address", e.Address))
			continue
		}
		card := cards[cardAt(cards, e.Address)]
		if reservedInFact(card) {
			continue
		}
		if b := blockerOf(card, cards, iommu, entries); b != "" {
			s.gpuMarks.set(e.Address, nil, ptrTo(blockerSentences[b]))
			continue
		}
		if _, err := s.detachCard(card); err != nil {
			s.gpuMarks.set(e.Address, nil, ptrTo(strings.TrimPrefix(err.Error(), ErrConflict.Error()+": ")))
			logger.Error("error when reserving a graphics card again", zap.String("address", e.Address), zap.Error(err))
			continue
		}
		logger.Info("reserved a graphics card for VMs again", zap.String("address", e.Address))
	}

	// the apps' file as the box is now: a card that moved or is gone is left out
	if err := s.writeGPUFiles(entries, cards); err != nil {
		logger.Error("error when writing the reserved graphics cards", zap.Error(err))
	}
}
