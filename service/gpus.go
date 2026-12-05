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

// deviceConfig changes a VM's definition by a device; libvirt's test driver
// cannot, so a test double replaces it.
type deviceConfig interface {
	Attach(l *golibvirt.Libvirt, dom golibvirt.Domain, device string) error
	Detach(l *golibvirt.Libvirt, dom golibvirt.Domain, device string) error
}

// libvirtDeviceConfig is deviceConfig on libvirt, in the definition only: a
// card is never plugged into a running VM.
type libvirtDeviceConfig struct{}

func (libvirtDeviceConfig) Attach(l *golibvirt.Libvirt, dom golibvirt.Domain, device string) error {
	return l.DomainAttachDeviceFlags(dom, device, uint32(golibvirt.DomainDeviceModifyConfig))
}

func (libvirtDeviceConfig) Detach(l *golibvirt.Libvirt, dom golibvirt.Domain, device string) error {
	return l.DomainDetachDeviceFlags(dom, device, uint32(golibvirt.DomainDeviceModifyConfig))
}

// joinedErrors is errors.Join on one line: the sentences reach the API and pending.
type joinedErrors []error

func (j joinedErrors) Error() string {
	parts := make([]string, len(j))
	for i, err := range j {
		parts[i] = err.Error()
	}
	return strings.Join(parts, "; ")
}

func (j joinedErrors) Unwrap() []error { return j }

func joinErrors(errs ...error) error {
	errs = slices.DeleteFunc(errs, func(err error) bool { return err == nil })
	if len(errs) == 0 {
		return nil
	}
	return joinedErrors(errs)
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

// givable: the card at address can go to a VM now: the entry's card is there,
// every function is on vfio-pci, and libvirt is not still answering about it.
func (s *VMs) givable(cards []hostpci.Card, entries []reservedGPU, address string) bool {
	i := cardAt(cards, address)
	if i < 0 {
		return false
	}
	uncertain, _ := s.gpuMarks.get(address)
	return !uncertain && isReserved(cards[i], cards, entries) && reservedInFact(cards[i])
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

// errGPUOff refuses a pause, or a live snapshot, of a VM with a card.
var errGPUOff = fmt.Errorf("%w: not with a graphics card: turn the VM off first", ErrConflict)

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

// tooLong says libvirt has not answered in time: the box did not let go of
// the card, or take it back. Unprefixed: the caller wraps it once.
func (s *VMs) tooLong(what string) error {
	limit := s.detachLimit.String()
	if s.detachLimit%time.Second == 0 {
		limit = fmt.Sprintf("%d seconds", int(s.detachLimit/time.Second))
	}
	return fmt.Errorf("the box did not %s the card in %s", what, limit)
}

// settleLate ends a late libvirt answer about a card: where its functions are
// now is read from /sys and logged, and the card is no longer uncertain.
func (s *VMs) settleLate(address string) {
	cards, _ := hostpci.List(s.sysPCI, s.sysIOMMU)
	if i := cardAt(cards, address); i >= 0 {
		drivers := make([]string, 0, len(cards[i].Functions))
		for _, f := range cards[i].Functions {
			drivers = append(drivers, f.Address+"="+f.Driver)
		}
		logger.Info("libvirt answered late about a graphics card; its functions are now on these drivers", zap.String("address", address), zap.Strings("drivers", drivers))
	} else {
		logger.Error("libvirt answered late about a graphics card that is no longer in the box", zap.String("address", address))
	}
	s.gpuMarks.set(address, ptrTo(false), nil)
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
				return nil, joinErrors(err, s.giveBack(card.Address, moved))
			}
			moved = append(moved, f)
		case <-time.After(s.detachLimit):
			s.gpuMarks.set(card.Address, ptrTo(true), nil)
			back := slices.Clone(moved)
			go func() {
				if err := <-done; err == nil {
					back = append([]hostpci.Function{f}, back...) // the late one first, then the ones before it
				} else {
					logger.Error("libvirt answered late, refusing to take a graphics card's function", zap.String("function", f.Address), zap.Error(err))
				}
				s.giveBackNow(back)
				s.settleLate(card.Address)
			}()
			logger.Error("libvirt did not answer about a graphics card in time", zap.String("function", f.Address), zap.Duration("limit", s.detachLimit))
			return nil, fmt.Errorf("%w: %w", ErrConflict, s.tooLong("let go of"))
		}
	}

	cards, _ := hostpci.List(s.sysPCI, s.sysIOMMU)
	if i := cardAt(cards, card.Address); i < 0 || !reservedInFact(cards[i]) {
		err := fmt.Errorf("%w: libvirt took the card, but not every function of it is on %s", ErrConflict, vfioDriver)
		return nil, joinErrors(err, s.giveBack(card.Address, moved))
	}

	return moved, nil
}

// giveBack re-attaches functions in order, each waited for detachLimit at
// most, and joins what libvirt refuses, unprefixed. A re-attach that does not
// answer in time leaves the card uncertain, and the rest to a goroutine that
// waits for it.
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
				if err := <-done; err != nil {
					logger.Error("libvirt answered late, refusing to give a graphics card's function back to the box", zap.String("function", f.Address), zap.Error(err))
				}
				s.giveBackNow(rest)
				s.settleLate(card)
			}()
			return joinErrors(append(errs, s.tooLong("take back"))...)
		}
	}
	return joinErrors(errs...)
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
			return stateErr(err)
		}
		state, err := s.state(l, dom)
		if err != nil {
			return stateErr(err)
		}
		if holdsCard(state) {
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
// gone is not taken, and left out of the apps' file. Then it starts the VMs
// libvirt could not start at the host's boot for want of those cards. It never
// fails the start.
func (s *VMs) ResumeReservations() {
	if !gpuSupported {
		return
	}

	// gpuMu is released first: each start takes it again around its check
	s.startAfterReservations(s.resumeReservations())
}

// resumeReservations is ResumeReservations under gpuMu; it answers the cards it
// took from the host's drivers.
func (s *VMs) resumeReservations() (taken []string) {
	s.gpuMu.Lock()
	defer s.gpuMu.Unlock()

	entries := s.reservedGPUs()
	if len(entries) == 0 {
		return nil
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
		if uncertain, _ := s.gpuMarks.get(e.Address); uncertain {
			logger.Error("libvirt has not answered about a reserved graphics card yet, it is not taken again", zap.String("address", e.Address))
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
		taken = append(taken, e.Address)
	}

	// the apps' file as the box is now: a card that moved or is gone is left out
	if err := s.writeGPUFiles(entries, cards); err != nil {
		logger.Error("error when writing the reserved graphics cards", zap.Error(err))
	}
	return taken
}

// startAfterReservations starts the VMs libvirt could not start at the host's
// boot: a card of theirs was taken from the host's drivers only now. Only the
// VMs CasaOS created, shut off, that libvirt starts with the host, and whose
// cards pass checkGPUs. Nothing while the machine gets ready for an upgrade,
// nor a VM the maintenance shut down (its resume starts it). Errors are logged.
func (s *VMs) startAfterReservations(taken []string) {
	if len(taken) == 0 {
		return
	}

	// held across the loop, so no maintenance begins meanwhile; the order is maint.mu, then gpuMu
	s.maint.mu.Lock()
	defer s.maint.mu.Unlock()
	if s.maint.state != "" {
		return
	}

	stopped := map[string]bool{}
	data, err := os.ReadFile(maintenanceFile())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		logger.Error("the record of the maintenance cannot be read, no VM with a graphics card is started", zap.Error(err))
		return
	}
	if err == nil {
		var record maintenanceRecord
		if err := json.Unmarshal(data, &record); err != nil {
			logger.Error("the record of the maintenance cannot be read, no VM with a graphics card is started", zap.Error(err))
			return
		}
		for _, id := range record.Running {
			stopped[id] = true
		}
	}

	l, err := s.conn.Get()
	if err != nil {
		logger.Error("error when starting the VMs with a graphics card", zap.Error(err))
		return
	}
	domains, _, err := l.ConnectListAllDomains(1, 0)
	if err != nil {
		logger.Error("error when starting the VMs with a graphics card", zap.Error(err))
		return
	}

	for _, dom := range domains {
		if stopped[uuidString(dom.UUID)] {
			continue
		}
		if on, err := l.DomainGetAutostart(dom); err != nil || on == 0 {
			continue
		}
		if state, _, err := l.DomainGetState(dom, 0); err != nil || golibvirt.DomainState(state) != golibvirt.DomainShutoff {
			continue
		}
		d, err := definition(l, dom)
		if err != nil || !slices.ContainsFunc(cardsOf(d), func(g libvirt.PCIDevice) bool { return slices.Contains(taken, g.Address) }) {
			continue
		}
		if err := s.startDomain(l, dom, d); err != nil {
			logger.Error("error when starting a VM with a graphics card after the host's boot", zap.String("vm", d.Name), zap.Error(err))
			continue
		}
		logger.Info("started a VM with a graphics card that libvirt could not start at the host's boot", zap.String("vm", d.Name))
	}
}

// definition reads a domain's inactive XML: what its next start will run.
func definition(l *golibvirt.Libvirt, dom golibvirt.Domain) (libvirt.Domain, error) {
	return readDomain(l, dom, golibvirt.DomainXMLInactive)
}

// readDomain reads a domain's XML with flags (0: what runs, or the definition of a VM that is off).
func readDomain(l *golibvirt.Libvirt, dom golibvirt.Domain, flags golibvirt.DomainXMLFlags) (libvirt.Domain, error) {
	desc, err := l.DomainGetXMLDesc(dom, flags)
	if err != nil {
		return libvirt.Domain{}, err
	}
	return libvirt.ParseDomainXML(desc)
}

// cardsOf is the graphics cards the guards hold d to: only a VM CasaOS created
// has them. A VM made outside it may pass through any PCI device (a network
// card, a managed card), which it starts and pauses with as it always did.
func cardsOf(d libvirt.Domain) []libvirt.PCIDevice {
	if d.Metadata == nil {
		return nil
	}
	return d.GPUs
}

// holdsCard: a VM in this state may have its card; only one shut off has let go of it.
func holdsCard(state string) bool { return state != libvirt.StateShutOff }

// stateErr makes a libvirt error about the state of things (a VM gone since it
// was listed, an operation its state forbids) a conflict, not a fault.
func stateErr(err error) error {
	if libvirt.IsOperationInvalid(err) || libvirt.IsNotFound(err) {
		return fmt.Errorf("%w: %s", ErrConflict, err)
	}
	return err
}

// startDefined starts dom with its definition d, as read with readErr. A
// definition that could not be read starts the VM as before the cards existed:
// libvirt's own error, if any, is the answer.
func (s *VMs) startDefined(l *golibvirt.Libvirt, dom golibvirt.Domain, d libvirt.Domain, readErr error) error {
	if readErr != nil {
		logger.Error("the definition of a VM cannot be read, it is started without looking at its graphics cards", zap.String("vm", uuidString(dom.UUID)), zap.Error(readErr))
		return l.DomainCreate(dom)
	}
	return s.startDomain(l, dom, d)
}

// startDomain starts dom, whose definition d was read. A VM with a graphics
// card starts under gpuMu, after checkGPUs on its definition read again: no
// reservation or release slips in between.
func (s *VMs) startDomain(l *golibvirt.Libvirt, dom golibvirt.Domain, d libvirt.Domain) error {
	// without a card there is nothing to check, and a start never waits behind a 30-second detach
	if len(cardsOf(d)) == 0 {
		return l.DomainCreate(dom)
	}

	s.gpuMu.Lock()
	defer s.gpuMu.Unlock()

	d, err := definition(l, dom)
	if err != nil {
		return err
	}
	if err := s.checkGPUs(l, d, uuid.UUID(dom.UUID)); err != nil {
		return err
	}
	// shortcut: a start that hangs holds gpuMu; bound it if the real-card measurements show slow starts
	return l.DomainCreate(dom)
}

// checkGPUs refuses to start d (VM id) while one of its cards cannot go to it:
// not in the box, not reserved (or libvirt still answering about it), or in
// another VM that is not shut off. nil when d has no card (or CasaOS did not
// create it). Under gpuMu.
func (s *VMs) checkGPUs(l *golibvirt.Libvirt, d libvirt.Domain, id uuid.UUID) error {
	gpus := cardsOf(d)
	if len(gpus) == 0 {
		return nil
	}

	cards, _ := hostpci.List(s.sysPCI, s.sysIOMMU)
	entries := s.reservedGPUs()
	owners, err := listGPUOwners(l, id)
	if err != nil {
		return err
	}

	for _, g := range gpus {
		if cardAt(cards, g.Address) < 0 {
			return fmt.Errorf("%w: its graphics card is not in this box (%s)", ErrConflict, g.Address)
		}
		if !s.givable(cards, entries, g.Address) {
			return fmt.Errorf("%w: its graphics card %s is not reserved for VMs", ErrConflict, g.Address)
		}
		o, ok := owners[g.Address]
		if !ok {
			continue
		}
		dom, err := l.DomainLookupByUUID(golibvirt.UUID(o.id))
		if err != nil {
			return stateErr(err)
		}
		state, err := s.state(l, dom)
		if err != nil {
			return stateErr(err)
		}
		if holdsCard(state) {
			return fmt.Errorf("%w: %s is using its graphics card %s", ErrConflict, o.title, g.Address)
		}
	}

	return nil
}

// gpusOf describes the cards of d's definition as the box has them now; the
// box is only read when d has one.
func (s *VMs) gpusOf(d libvirt.Domain) []codegen.VMGPU {
	gpus := cardsOf(d)
	out := make([]codegen.VMGPU, 0, len(gpus))
	if len(gpus) == 0 {
		return out
	}

	cards, _ := hostpci.List(s.sysPCI, s.sysIOMMU)
	entries := s.reservedGPUs()
	for _, g := range gpus {
		v := codegen.VMGPU{Address: g.Address, Reserved: s.givable(cards, entries, g.Address)}
		if i := cardAt(cards, g.Address); i >= 0 {
			v.Present = true
			v.Name = ptrTo(cards[i].Name)
			v.Vendor = ptrTo(codegen.VMGPUVendor(cards[i].Vendor))
		}
		out = append(out, v)
	}
	return out
}

// functionsOf is every host function of d's card at address (its display
// function): the ones on the same domain:bus:slot.
func functionsOf(d libvirt.Domain, address string) []string {
	slot := address[:strings.LastIndex(address, ".")+1]
	return slices.DeleteFunc(slices.Clone(d.PCIFunctions), func(f string) bool { return !strings.HasPrefix(f, slot) })
}

// detachFunction takes a host function out of the VM's definition, named by
// its source alone.
func (s *VMs) detachFunction(l *golibvirt.Libvirt, dom golibvirt.Domain, function string) error {
	device, err := libvirt.BuildPCIHostdevSourceXML(function)
	if err != nil {
		return err
	}
	return stateErr(s.gpuDevs.Detach(l, dom, device))
}

// detachCards takes every function of the cards out of the VM's definition,
// then reads it again: libvirt answering yes is not taken for the card gone.
func (s *VMs) detachCards(l *golibvirt.Libvirt, dom golibvirt.Domain, d libvirt.Domain, cards []string) error {
	for _, c := range cards {
		for _, f := range functionsOf(d, c) {
			if err := s.detachFunction(l, dom, f); err != nil {
				return fmt.Errorf("take back the graphics card %s: %w", c, err)
			}
		}
	}

	after, err := definition(l, dom)
	if err != nil {
		return err
	}
	for _, c := range cards {
		if len(functionsOf(after, c)) > 0 {
			return fmt.Errorf("%w: the graphics card %s could not be taken out of the VM", ErrConflict, c)
		}
	}
	return nil
}

// SetGPUs gives a VM that is off exactly the reserved cards asked for, every
// function of a card on one free root port; those not asked for any more are
// taken back first.
func (s *VMs) SetGPUs(id uuid.UUID, wanted []codegen.GPUID) (codegen.VM, error) {
	if !gpuSupported {
		return codegen.VM{}, fmt.Errorf("%w: graphics cards cannot be given to VMs on this machine", ErrInvalid)
	}

	want := make([]string, 0, len(wanted))
	for _, w := range wanted {
		if !hostpci.ValidAddress(w.Address) {
			return codegen.VM{}, fmt.Errorf("%w: %q is not a PCI address", ErrInvalid, w.Address)
		}
		if !slices.Contains(want, w.Address) {
			want = append(want, w.Address)
		}
	}

	// before the state is read: a start of a VM with a card holds it through DomainCreate,
	// and a reservation or a release waits for this one
	s.gpuMu.Lock()
	defer s.gpuMu.Unlock()

	l, dom, err := s.lookup(id)
	if err != nil {
		return codegen.VM{}, err
	}

	state, err := s.state(l, dom)
	if err != nil {
		return codegen.VM{}, err
	}
	if state == libvirt.StateCreating {
		return codegen.VM{}, fmt.Errorf("%w: the VM is still being created", ErrConflict)
	}

	d, err := definition(l, dom)
	if err != nil {
		return codegen.VM{}, err
	}
	if d.Metadata == nil {
		return codegen.VM{}, fmt.Errorf("%w: CasaOS did not create this VM, so it does not change its devices", ErrConflict)
	}
	if holdsCard(state) {
		return codegen.VM{}, fmt.Errorf("%w: the VM is %s; turn the VM off first", ErrConflict, state)
	}

	var add []hostpci.Card
	for _, a := range want {
		if !slices.ContainsFunc(d.GPUs, func(g libvirt.PCIDevice) bool { return g.Address == a }) {
			add = append(add, hostpci.Card{Address: a})
		}
	}

	if len(add) > 0 {
		if !d.UEFI {
			return codegen.VM{}, fmt.Errorf("%w: a graphics card needs a UEFI VM", ErrConflict)
		}

		cards, _ := hostpci.List(s.sysPCI, s.sysIOMMU)
		entries := s.reservedGPUs()
		owners, err := listGPUOwners(l, id)
		if err != nil {
			return codegen.VM{}, err
		}
		for n, c := range add {
			i := cardAt(cards, c.Address)
			switch {
			case i < 0:
				return codegen.VM{}, fmt.Errorf("%w: this box has no graphics card at %s", ErrInvalid, c.Address)
			case !s.givable(cards, entries, c.Address):
				return codegen.VM{}, fmt.Errorf("%w: the card at %s is not reserved for VMs; reserve it first", ErrConflict, c.Address)
			}
			if o, ok := owners[c.Address]; ok {
				return codegen.VM{}, fmt.Errorf("%w: %s has the card at %s already", ErrConflict, o.title, c.Address)
			}
			add[n] = cards[i]
		}
	}

	// taken back first, so that a failure halfway leaves the VM with less, not more
	var removed []string
	for _, g := range d.GPUs {
		if !slices.Contains(want, g.Address) {
			removed = append(removed, g.Address)
		}
	}
	if len(removed) > 0 {
		if err := s.detachCards(l, dom, d, removed); err != nil {
			return codegen.VM{}, err
		}
		logger.Info("took graphics cards back from a VM", zap.String("vm", d.Name), zap.Strings("cards", removed))
	}

	for n, c := range add {
		if err := s.attachCard(l, dom, c); err != nil {
			// the cards this call gave go too: the VM gets all it was asked, or none of it
			for _, given := range add[:n] {
				for _, f := range given.Functions {
					if err := s.detachFunction(l, dom, f.Address); err != nil {
						logger.Error("error when taking back a graphics card given in a call that failed", zap.String("function", f.Address), zap.Error(err))
					}
				}
			}
			return codegen.VM{}, err
		}
		logger.Info("gave a graphics card to a VM", zap.String("vm", d.Name), zap.String("card", c.Address))
	}

	return s.toVM(l, dom)
}

// attachCard puts every function of c on a free root port of the VM, guest
// function as on the host; a function libvirt refuses takes the ones given
// before it back, so no half card is left.
func (s *VMs) attachCard(l *golibvirt.Libvirt, dom golibvirt.Domain, c hostpci.Card) error {
	// read again for each card, so that two never share a port
	desc, err := l.DomainGetXMLDesc(dom, golibvirt.DomainXMLInactive)
	if err != nil {
		return err
	}
	bus, err := libvirt.FreeRootPort(desc)
	if err != nil {
		return fmt.Errorf("%w: no free PCIe port in the VM for the card at %s", ErrConflict, c.Address)
	}

	var given []string
	for _, f := range c.Functions {
		device, err := libvirt.BuildPCIHostdevXML(f.Address, bus, int(f.Address[len(f.Address)-1]-'0'), len(c.Functions) > 1)
		if err == nil {
			err = s.gpuDevs.Attach(l, dom, device)
		}
		if err != nil {
			for _, back := range given {
				if err := s.detachFunction(l, dom, back); err != nil {
					logger.Error("error when taking back part of a graphics card that could not be given whole", zap.String("function", back), zap.Error(err))
				}
			}
			if libvirt.IsOperationInvalid(err) {
				return fmt.Errorf("%w: %s", ErrConflict, err)
			}
			return fmt.Errorf("give the graphics card %s: %w", c.Address, err)
		}
		given = append(given, f.Address)
	}
	return nil
}
