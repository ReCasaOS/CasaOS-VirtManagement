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
	"only_card":    "it is the box's only graphics card",
}

// reservedInFact: every function of the card is on vfio-pci.
func reservedInFact(c hostpci.Card) bool {
	return !slices.ContainsFunc(c.Functions, func(f hostpci.Function) bool { return f.Driver != vfioDriver })
}

// gpuOwners maps a card's host address to the VM whose definition has it,
// among all domains; except (uuid.Nil: none) is left out. A card in several
// definitions goes to an active one.
func gpuOwners(l *golibvirt.Libvirt, except uuid.UUID) map[string]usbOwner {
	owners := map[string]usbOwner{}

	domains, _, err := l.ConnectListAllDomains(1, 0)
	if err != nil {
		return owners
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

	return owners
}

// reservedGPUs reads the state file; a missing or broken one reserves nothing.
func (s *VMs) reservedGPUs() []reservedGPU {
	data, err := os.ReadFile(s.gpuStateFile)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			logger.Error("error when reading the reserved graphics cards", zap.String("path", s.gpuStateFile), zap.Error(err))
		}
		return nil
	}

	var entries []reservedGPU
	if err := json.Unmarshal(data, &entries); err != nil {
		logger.Error("the reserved graphics cards file is broken, no card is reserved", zap.String("path", s.gpuStateFile), zap.Error(err))
		return nil
	}

	return entries
}

// writeGPUFiles rewrites the state file and the apps' file, each whole or not at all.
func (s *VMs) writeGPUFiles(entries []reservedGPU) error {
	data, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	var lines strings.Builder
	for _, e := range entries {
		lines.WriteString(e.Address + "\n")
	}

	if err := writeFileAtomic(s.gpuStateFile, data); err != nil {
		return err
	}
	return writeFileAtomic(s.gpuAppsFile, []byte(lines.String()))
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

// HostGPUs lists the host's graphics cards, and the reserved ones that are no
// longer there. Without libvirt, no card names its VM.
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
	entryOf := func(address string) (reservedGPU, bool) {
		i := slices.IndexFunc(entries, func(e reservedGPU) bool { return e.Address == address })
		if i < 0 {
			return reservedGPU{}, false
		}
		return entries[i], true
	}

	for _, c := range cards {
		g := codegen.HostGPU{Address: c.Address, Vendor: codegen.HostGPUVendor(c.Vendor), Name: c.Name, Group: c.Group,
			BootDisplay: c.BootDisplay, Functions: pciFunctions(c.Functions), Strangers: pciFunctions(c.Strangers)}
		if c.Driver != "" {
			g.Driver = &c.Driver
		}
		if b := c.Blocker(iommu, len(cards)); b != "" {
			blocker := codegen.HostGPUBlocker(b)
			g.Blocker = &blocker
		}
		if e, ok := entryOf(c.Address); ok {
			g.Reserved = true
			if e.VendorID != c.VendorID || e.DeviceID != c.DeviceID {
				g.Moved = ptrTo(true)
			}
		}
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

	// reserved, and no device at that address now
	for _, e := range entries {
		if slices.ContainsFunc(cards, func(c hostpci.Card) bool { return c.Address == e.Address }) {
			continue
		}
		g := codegen.HostGPU{Address: e.Address, Vendor: "other", Name: fmt.Sprintf("GPU (%s:%s)", e.VendorID, e.DeviceID), Group: -1,
			Functions: []codegen.HostPCIFunction{}, Strangers: []codegen.HostPCIFunction{}, Reserved: true, Pending: ptrTo(notHere)}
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

func (s *VMs) reserveGPU(address string) error {
	cards, iommu := hostpci.List(s.sysPCI, s.sysIOMMU)
	i := slices.IndexFunc(cards, func(c hostpci.Card) bool { return c.Address == address })
	if i < 0 {
		return fmt.Errorf("%w: this box has no graphics card at %s", ErrInvalid, address)
	}
	card := cards[i]

	if b := card.Blocker(iommu, len(cards)); b != "" {
		return fmt.Errorf("%w: %s", ErrConflict, blockerSentences[b])
	}
	if uncertain, _ := s.gpuMarks.get(address); uncertain {
		return fmt.Errorf("%w: libvirt has not answered about this card yet", ErrConflict)
	}

	if err := s.detachCard(card); err != nil {
		return err
	}

	entries := slices.DeleteFunc(s.reservedGPUs(), func(e reservedGPU) bool { return e.Address == address })
	entries = append(entries, reservedGPU{Address: address, VendorID: card.VendorID, DeviceID: card.DeviceID})
	if err := s.writeGPUFiles(entries); err != nil {
		s.reattachFunctions(card.Functions)
		return err
	}

	s.gpuMarks.set(address, nil, ptrTo(""))
	logger.Info("reserved a graphics card for VMs", zap.String("address", address), zap.String("name", card.Name))

	return nil
}

// detachCard hands every function of the card to vfio-pci, in order. On a
// failure the functions already taken are given back. Success is read from
// /sys afterwards, not from libvirt's answer alone.
func (s *VMs) detachCard(card hostpci.Card) error {
	for i, f := range card.Functions {
		if err := s.detach(card.Address, f.Address); err != nil {
			s.reattachFunctions(card.Functions[:i])
			return err
		}
	}

	cards, _ := hostpci.List(s.sysPCI, s.sysIOMMU)
	i := slices.IndexFunc(cards, func(c hostpci.Card) bool { return c.Address == card.Address })
	if i < 0 || !reservedInFact(cards[i]) {
		s.reattachFunctions(card.Functions)
		return fmt.Errorf("%w: libvirt took the card, but not every function of it is on %s", ErrConflict, vfioDriver)
	}

	return nil
}

// detach asks libvirt for one function, waiting detachLimit at most: the call
// cannot be cancelled, so it runs on its own and the card is marked uncertain
// until it returns.
func (s *VMs) detach(card, function string) error {
	done := make(chan error, 1)
	go func() { done <- s.nodeDevs.Detach(hostpci.NodeDeviceName(function)) }()

	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("%w: libvirt could not take %s from the box: %v", ErrConflict, function, err)
		}
		return nil
	case <-time.After(s.detachLimit):
		s.gpuMarks.set(card, ptrTo(true), nil)
		go func() {
			err := <-done
			s.gpuMarks.set(card, ptrTo(false), nil)
			logger.Info("libvirt answered late about a graphics card", zap.String("function", function), zap.Error(err))
		}()
		logger.Error("libvirt did not answer about a graphics card in time", zap.String("function", function), zap.Duration("limit", s.detachLimit))
		return fmt.Errorf("%w: the box did not let go of the card in 30 seconds", ErrConflict)
	}
}

// reattachFunctions gives functions back to the box after a failed reservation, logging what libvirt refuses.
func (s *VMs) reattachFunctions(functions []hostpci.Function) {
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

	entries := s.reservedGPUs()
	cards, _ := hostpci.List(s.sysPCI, s.sysIOMMU)
	inFile := slices.ContainsFunc(entries, func(e reservedGPU) bool { return e.Address == address })
	i := slices.IndexFunc(cards, func(c hostpci.Card) bool { return c.Address == address })
	if !inFile && i < 0 {
		return fmt.Errorf("%w: this box has no graphics card at %s", ErrInvalid, address)
	}
	if uncertain, _ := s.gpuMarks.get(address); uncertain {
		return fmt.Errorf("%w: libvirt has not answered about this card yet", ErrConflict)
	}

	if o, ok := gpuOwners(l, uuid.Nil)[address]; ok {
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

	var entry reservedGPU
	entries = slices.DeleteFunc(entries, func(e reservedGPU) bool {
		if e.Address == address {
			entry = e
			return true
		}
		return false
	})
	if err := s.writeGPUFiles(entries); err != nil {
		return err
	}
	s.gpuMarks.set(address, nil, ptrTo(""))

	// nothing to give back when the device there is not the one reserved
	if i < 0 || (inFile && (entry.VendorID != cards[i].VendorID || entry.DeviceID != cards[i].DeviceID)) {
		return nil
	}
	for _, f := range cards[i].Functions {
		if err := s.nodeDevs.Reattach(hostpci.NodeDeviceName(f.Address)); err != nil {
			return fmt.Errorf("%w: libvirt could not give %s back to the box: %v", ErrConflict, f.Address, err)
		}
	}
	logger.Info("gave a graphics card back to the box", zap.String("address", address))

	return nil
}

// ResumeReservations hands the reserved cards to vfio-pci again at service
// start. A card it cannot take is listed with why; it never fails the start.
func (s *VMs) ResumeReservations() {
	if !gpuSupported {
		return
	}

	s.gpuMu.Lock()
	defer s.gpuMu.Unlock()

	cards, iommu := hostpci.List(s.sysPCI, s.sysIOMMU)
	for _, e := range s.reservedGPUs() {
		i := slices.IndexFunc(cards, func(c hostpci.Card) bool { return c.Address == e.Address })
		switch {
		case i < 0:
			logger.Error("a reserved graphics card is not in this box now", zap.String("address", e.Address))
		case cards[i].VendorID != e.VendorID || cards[i].DeviceID != e.DeviceID:
			logger.Error("another card sits where a reserved graphics card was, it is not taken", zap.String("address", e.Address))
		case reservedInFact(cards[i]):
		case cards[i].Blocker(iommu, len(cards)) != "":
			s.gpuMarks.set(e.Address, nil, ptrTo(blockerSentences[cards[i].Blocker(iommu, len(cards))]))
		default:
			if err := s.detachCard(cards[i]); err != nil {
				s.gpuMarks.set(e.Address, nil, ptrTo(strings.TrimPrefix(err.Error(), ErrConflict.Error()+": ")))
				logger.Error("error when reserving a graphics card again", zap.String("address", e.Address), zap.Error(err))
				continue
			}
			logger.Info("reserved a graphics card for VMs again", zap.String("address", e.Address))
		}
	}
}
