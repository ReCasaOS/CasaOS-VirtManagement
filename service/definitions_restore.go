package service

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	golibvirt "github.com/digitalocean/go-libvirt"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/ReCasaOS/CasaOS-VirtManagement/pkg/hostnet"
	"github.com/ReCasaOS/CasaOS-VirtManagement/pkg/hostusb"
	"github.com/ReCasaOS/CasaOS-VirtManagement/pkg/libvirt"
)

// What became of a VM of a copy of the definitions that was put back.
const (
	StateRestored    = "restored"
	StatePresent     = "present"      // a VM of that name or id is already here: nothing was touched
	StateMissingDisk = "missing_disk" // Detail is the disk that is not on this machine
	StateRefused     = "refused"      // Detail is why
)

// RestoredVM is the outcome for one VM; Notes say what it came back without.
type RestoredVM struct {
	Name   string   `json:"name"`
	Title  string   `json:"title"`
	State  string   `json:"state"`
	Detail string   `json:"detail,omitempty"`
	Notes  []string `json:"notes,omitempty"`
}

// planRestore decides without touching anything: present, missing_disk, or a
// State left empty for a VM to define. A VM is never defined without its
// disks: it would show, then refuse to start.
func planRestore(entry DefinitionEntry, disks []string, exists func(name, uuid string) (bool, error)) RestoredVM {
	vm := RestoredVM{Name: entry.Name, Title: entry.Title}
	if vm.Title == "" {
		vm.Title = entry.Name
	}

	here, err := exists(entry.Name, entry.UUID)
	if err != nil {
		// it may be here, and running: nothing of it is touched
		vm.State, vm.Detail = StateRefused, "libvirt could not say whether it is already here: "+err.Error()
		return vm
	}
	if here {
		vm.State = StatePresent
		return vm
	}
	for _, disk := range disks {
		if _, err := os.Stat(disk); err != nil {
			vm.State, vm.Detail = StateMissingDisk, disk
			return vm
		}
	}

	return vm
}

// nvramHome is where libvirt keeps the UEFI variables of its domains. The path
// comes out of a definition this machine did not write: nothing is written
// anywhere else.
var nvramHome = "/var/lib/libvirt/qemu/nvram"

// foreignDisk and qemuArguments are what a definition of this module never has.
var (
	foreignDisk   = regexp.MustCompile(`<disk\b[^>]*\btype=['"]([^'"]*)['"]`)
	qemuArguments = regexp.MustCompile(`<qemu:|xmlns:qemu=`)
)

// foreign says why a definition is not one this module wrote, "" when it is.
// The copy comes out of a backup, and what is defined here runs as root's QEMU.
func foreign(domainXML string, d libvirt.Domain) string {
	if d.Metadata == nil {
		return "it is not a virtual machine of this module"
	}
	if qemuArguments.MatchString(domainXML) {
		return "it passes arguments of its own to QEMU"
	}
	for _, disk := range foreignDisk.FindAllStringSubmatch(domainXML, -1) {
		if disk[1] != "file" {
			return "it has a disk that is not a file"
		}
	}

	return ""
}

// placeNVRAM copies name's UEFI variables and their snapshot copies from dir
// to where the definition keeps them, and returns what it wrote: a file that
// is already there is left as it is. libvirt gives the files to the user QEMU
// runs as when the VM starts.
func placeNVRAM(dir, name, nvram string) ([]string, error) {
	if nvram == "" {
		return nil, nil
	}
	if filepath.Dir(filepath.Clean(nvram)) != filepath.Clean(nvramHome) || filepath.Clean(nvram) != nvram {
		return nil, fmt.Errorf("they are kept outside %s", nvramHome)
	}

	copies := map[string]string{filepath.Join(dir, name+".nvram"): nvram}
	prefix := name + ".nvram.snapshot-"
	found, _ := filepath.Glob(filepath.Join(dir, prefix+"*"))
	for _, f := range found {
		if id := strings.TrimPrefix(filepath.Base(f), prefix); definitionName.MatchString(id) {
			copies[f] = nvramCopy(nvram, id)
		}
	}

	var placed []string
	for src, dst := range copies {
		// a link in the copy is not followed, and what this machine has is not replaced
		if info, err := os.Lstat(src); err != nil || !info.Mode().IsRegular() {
			continue
		}
		if _, err := os.Lstat(dst); err == nil {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return placed, err
		}
		if _, err := copyIfThere(src, dst); err != nil {
			return placed, err
		}
		placed = append(placed, dst)
	}

	return placed, nil
}

func removeAll(paths []string) {
	for _, p := range paths {
		_ = os.Remove(p)
	}
}

// RestoreDefinitions defines again the VMs of the copy in dir that this
// libvirt does not have and whose disks are all here, in the order of their
// names. It reads the disks' presence and nothing else of them. It can be run
// again: what it put back is then already here.
func (s *VMs) RestoreDefinitions(l *golibvirt.Libvirt, dir string) ([]RestoredVM, error) {
	index, err := readDefinitionIndex(dir)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(index.VMs, func(a, b DefinitionEntry) int { return strings.Compare(a.Name, b.Name) })

	// absent only when libvirt says so: an answer that failed says nothing
	exists := func(name, id string) (bool, error) {
		_, err := l.DomainLookupByName(name)
		if err == nil || !libvirt.IsNotFound(err) {
			return err == nil, err
		}
		parsed, err := uuid.Parse(id)
		if err != nil {
			return false, nil
		}
		_, err = l.DomainLookupByUUID(golibvirt.UUID(parsed))
		if err == nil || !libvirt.IsNotFound(err) {
			return err == nil, err
		}

		return false, nil
	}

	out := make([]RestoredVM, 0, len(index.VMs))
	var toStart []int
	var doms []golibvirt.Domain
	for _, entry := range index.VMs {
		vm, dom, ok := s.restoreDefinition(l, dir, entry, exists)
		if ok && entry.Autostart {
			toStart = append(toStart, len(out))
		}
		out = append(out, vm)
		doms = append(doms, dom)
	}

	// the forwards of the VMs that came back with their address
	s.applyFirewall(l)

	// what a start of the box would do
	for _, i := range toStart {
		if err := l.DomainCreate(doms[i]); err != nil {
			out[i].Notes = append(out[i].Notes, "it could not be started: "+err.Error())
		}
	}

	return out, nil
}

// restoreDefinition puts one VM back, and says whether it defined it.
func (s *VMs) restoreDefinition(l *golibvirt.Libvirt, dir string, entry DefinitionEntry, exists func(name, uuid string) (bool, error)) (RestoredVM, golibvirt.Domain, bool) {
	refused := func(vm RestoredVM, why string) (RestoredVM, golibvirt.Domain, bool) {
		vm.State, vm.Detail = StateRefused, why
		return vm, golibvirt.Domain{}, false
	}

	raw, err := os.ReadFile(filepath.Join(dir, entry.Name+".xml"))
	if err != nil {
		// still present or not: a VM that is here needs no definition
		if vm := planRestore(entry, nil, exists); vm.State != "" {
			return vm, golibvirt.Domain{}, false
		}
		return refused(planRestore(entry, nil, func(string, string) (bool, error) { return false, nil }), "its definition is not in the copy")
	}
	d, err := libvirt.ParseDomainXML(string(raw))
	if err != nil || d.Name != entry.Name {
		return refused(RestoredVM{Name: entry.Name, Title: entry.Title}, "its definition cannot be read")
	}
	entry.UUID = d.UUID // the definition is what gets defined: its id is the one to look for

	disks := make([]string, 0, len(d.Disks))
	for _, disk := range d.Disks {
		disks = append(disks, disk.Path)
	}
	vm := planRestore(entry, disks, exists)
	if vm.State != "" {
		return vm, golibvirt.Domain{}, false
	}
	if why := foreign(string(raw), d); why != "" {
		return refused(vm, why)
	}

	placed, err := placeNVRAM(dir, entry.Name, d.NVRAM)
	if err != nil {
		removeAll(placed)
		return refused(vm, "its UEFI variables could not be put back: "+err.Error())
	}

	desc := libvirt.Rehost(string(raw), libvirt.Virtiofsd())
	dom, err := l.DomainDefineXMLFlags(desc, golibvirt.DomainDefineValidate)
	if err != nil {
		// the firmware files libvirt picked on the other machine may not be on this one
		if again, changed := libvirt.WithoutResolvedFirmware(desc); changed {
			if d2, err2 := l.DomainDefineXMLFlags(again, golibvirt.DomainDefineValidate); err2 == nil {
				dom, err = d2, nil
			}
		}
	}
	if err != nil {
		removeAll(placed)
		return refused(vm, err.Error())
	}
	vm.State = StateRestored

	if mac, ok := s.onCasaOS(d); ok && entry.Address != "" {
		if fixed, err := s.setAddress(l, mac, entry.Address); err != nil || !fixed {
			vm.Notes = append(vm.Notes, fmt.Sprintf("it no longer has the fixed address %s, so its ports are no longer forwarded: %v", entry.Address, err))
		}
	}
	if entry.Autostart {
		if err := setAutostart(l, dom, true); err != nil {
			vm.Notes = append(vm.Notes, "it no longer starts with the box: "+err.Error())
		}
	}

	if d.CDROM != "" {
		if _, err := os.Stat(d.CDROM); errors.Is(err, os.ErrNotExist) {
			note := "the image in its CD-ROM drive is not on this machine: the drive was emptied"
			if _, err := s.SetCDROM(uuid.UUID(dom.UUID), ""); err != nil {
				note = "the image in its CD-ROM drive is not on this machine: " + d.CDROM
				logger.Error("error when emptying the CD-ROM drive of a VM put back", zap.String("vm", d.Name), zap.Error(err))
			}
			vm.Notes = append(vm.Notes, note)
		}
	}
	for _, share := range d.Shares {
		if _, err := os.Stat(share.Source); err != nil {
			vm.Notes = append(vm.Notes, "the shared folder "+share.Source+" is not on this machine")
		}
	}
	for _, nic := range d.NICs {
		if nic.Type != "network" && nic.Source != "" {
			if _, err := os.Stat(filepath.Join(hostnet.SysClassNet, nic.Source)); err != nil {
				vm.Notes = append(vm.Notes, "the network card "+nic.Source+" is not on this machine")
			}
		}
	}
	if len(d.USB) > 0 {
		here := hostUSB()
		for _, usb := range d.USB {
			if !slices.ContainsFunc(here, func(h hostusb.Device) bool { return h.Vendor == usb.Vendor && h.Product == usb.Product }) {
				vm.Notes = append(vm.Notes, "the USB device "+usb.Vendor+":"+usb.Product+" is not plugged into this machine")
			}
		}
	}

	return vm, dom, true
}
