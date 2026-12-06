package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	golibvirt "github.com/digitalocean/go-libvirt"
	"go.uber.org/zap"

	"github.com/ReCasaOS/CasaOS-VirtManagement/pkg/config"
	"github.com/ReCasaOS/CasaOS-VirtManagement/pkg/libvirt"
	"github.com/ReCasaOS/CasaOS-VirtManagement/pkg/vmstats"
)

// The copy of the definitions: libvirt is the only state of a VM, and it lives
// on the system disk. This folder holds what is needed to define each VM
// again, so that a backup of the box takes it: <name>.xml (the definition, with
// its secrets), <name>.nvram and <name>.nvram.snapshot-<id> (the UEFI variables
// and their snapshot copies) and index.json, which names them.

const definitionsIndex = "index.json"

// DefinitionEntry is one VM of the copy, as index.json names it.
type DefinitionEntry struct {
	Name      string `json:"name"`
	UUID      string `json:"uuid"`
	Title     string `json:"title"`
	Autostart bool   `json:"autostart"`
	// Address is its fixed address on the CasaOS network, which the network holds, not the definition.
	Address string   `json:"address,omitempty"`
	Disks   []string `json:"disks"`
}

// DefinitionIndex is index.json.
type DefinitionIndex struct {
	VMs []DefinitionEntry `json:"vms"`
}

// definitionOf is a VM to copy: NVRAM is the file libvirt keeps its UEFI
// variables in ("" without one), Snapshots the ids whose copies sit next to it.
type definitionOf struct {
	Entry     DefinitionEntry
	XML       string
	NVRAM     string
	Snapshots []string
}

// definitionName is what a file of the copy may be named after: never a path.
var definitionName = regexp.MustCompile(`^[0-9A-Za-z_][0-9A-Za-z_.-]{0,63}$`)

// writeFileAtomic never leaves a half-written file under name.
func writeFileAtomic(name string, content []byte) error {
	// the passes are many and most change nothing
	if was, err := os.ReadFile(name); err == nil && bytes.Equal(was, content) {
		return nil
	}
	tmp, err := os.CreateTemp(filepath.Dir(name), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())

	if _, err := tmp.Write(content); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}

	return os.Rename(tmp.Name(), name) // CreateTemp made it 0600
}

// copyIfThere copies src to dst and says whether src was there.
func copyIfThere(src, dst string) (bool, error) {
	content, err := os.ReadFile(src)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	return true, writeFileAtomic(dst, content)
}

// writeDefinitions makes dir the copy of vms: their files, then the index, then
// nothing else. A VM whose name could not be a file name is left out.
func writeDefinitions(dir string, vms []definitionOf) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	keep := map[string]bool{definitionsIndex: true}
	index := DefinitionIndex{VMs: []DefinitionEntry{}}
	for _, vm := range vms {
		name := vm.Entry.Name
		if !definitionName.MatchString(name) {
			logger.Error("a VM is left out of the copy of the definitions: its name cannot be a file name", zap.String("name", name))
			continue
		}

		if err := writeFileAtomic(filepath.Join(dir, name+".xml"), []byte(vm.XML)); err != nil {
			return err
		}
		keep[name+".xml"] = true

		if vm.NVRAM != "" {
			copies := map[string]string{vm.NVRAM: name + ".nvram"}
			for _, id := range vm.Snapshots {
				if definitionName.MatchString(id) {
					copies[nvramCopy(vm.NVRAM, id)] = name + ".nvram.snapshot-" + id
				}
			}
			for src, dst := range copies {
				there, err := copyIfThere(src, filepath.Join(dir, dst))
				if err != nil {
					return err
				}
				keep[dst] = there
			}
		}

		index.VMs = append(index.VMs, vm.Entry)
	}
	slices.SortFunc(index.VMs, func(a, b DefinitionEntry) int { return strings.Compare(a.Name, b.Name) })

	raw, err := json.MarshalIndent(index, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFileAtomic(filepath.Join(dir, definitionsIndex), raw); err != nil {
		return err
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !keep[e.Name()] {
			_ = os.RemoveAll(filepath.Join(dir, e.Name()))
		}
	}

	return nil
}

// readDefinitionIndex reads dir's index; an entry whose name could not be a
// file name is dropped, since every other file is found by that name.
func readDefinitionIndex(dir string) (DefinitionIndex, error) {
	raw, err := os.ReadFile(filepath.Join(dir, definitionsIndex))
	if err != nil {
		return DefinitionIndex{}, err
	}

	var index DefinitionIndex
	if err := json.Unmarshal(raw, &index); err != nil {
		return DefinitionIndex{}, err
	}
	index.VMs = slices.DeleteFunc(index.VMs, func(e DefinitionEntry) bool { return !definitionName.MatchString(e.Name) })

	return index, nil
}

// forgetDefinitions takes the VMs called names out of dir's copy: they were
// deleted. No copy at all is nothing to forget.
func forgetDefinitions(dir string, names []string) error {
	index, err := readDefinitionIndex(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}

	index.VMs = slices.DeleteFunc(index.VMs, func(e DefinitionEntry) bool { return slices.Contains(names, e.Name) })
	raw, err := json.MarshalIndent(index, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFileAtomic(filepath.Join(dir, definitionsIndex), raw); err != nil {
		return err
	}

	for _, name := range names {
		if !definitionName.MatchString(name) {
			continue
		}
		files, _ := filepath.Glob(filepath.Join(dir, name+".nvram*"))
		for _, f := range append(files, filepath.Join(dir, name+".xml")) {
			_ = os.Remove(f)
		}
	}

	return nil
}

// SyncDefinitions makes the copy say what libvirt says now. When libvirt cannot
// be read, or lists no VM of ours, nothing is written: a libvirt that was
// reinstalled or emptied must not erase the only record of the VMs. A deleted
// VM leaves the copy by forgetDefinitions, on libvirt's own word.
func (s *VMs) SyncDefinitions() error {
	l, err := s.conn.Get()
	if err != nil {
		return err
	}

	domains, _, err := l.ConnectListAllDomains(1, 0)
	if err != nil {
		return err
	}

	var vms []definitionOf
	for _, dom := range domains {
		desc, err := l.DomainGetXMLDesc(dom, golibvirt.DomainXMLInactive|golibvirt.DomainXMLSecure)
		if err != nil {
			if libvirt.IsNotFound(err) { // undefined while listing
				continue
			}
			return err
		}
		d, err := libvirt.ParseDomainXML(desc)
		if err != nil {
			return err
		}
		if d.Metadata == nil {
			continue
		}

		vm := definitionOf{Entry: DefinitionEntry{Name: d.Name, UUID: d.UUID, Title: titleOf(d), Disks: []string{}}, XML: desc, NVRAM: d.NVRAM}
		for _, disk := range d.Disks {
			vm.Entry.Disks = append(vm.Entry.Disks, disk.Path)
		}
		for _, sn := range d.Metadata.Snapshots {
			vm.Snapshots = append(vm.Snapshots, sn.ID)
		}
		if on, err := l.DomainGetAutostart(dom); err == nil {
			vm.Entry.Autostart = on != 0
		}
		if mac, ok := s.onCasaOS(d); ok {
			if _, info, err := s.casaosNetwork(l); err == nil {
				vm.Entry.Address = info.IPOf(mac)
			}
		}
		vms = append(vms, vm)
	}
	if len(vms) == 0 {
		return nil
	}

	s.defMu.Lock()
	defer s.defMu.Unlock()

	return writeDefinitions(config.DefinitionsInfo.Path, vms)
}

// QueueDefinitionsSync asks RunDefinitions for a pass; it never blocks.
func (s *VMs) QueueDefinitionsSync() {
	if s == nil {
		return
	}
	select {
	case s.defQueue <- struct{}{}:
	default: // a pass is already waiting, and it will see this change too
	}
}

// DefinitionChanged is the hook for Events.OnChanged.
func (s *VMs) DefinitionChanged(ev vmstats.LifecycleEvent) {
	if ev.Event == golibvirt.DomainEventUndefined {
		s.defMu.Lock()
		s.defGone = append(s.defGone, ev.Name)
		s.defMu.Unlock()
	}
	s.QueueDefinitionsSync()
}

// definitionsPass is one pass of RunDefinitions.
func (s *VMs) definitionsPass() {
	s.defMu.Lock()
	gone := s.defGone
	s.defGone = nil
	var err error
	if len(gone) > 0 {
		err = forgetDefinitions(config.DefinitionsInfo.Path, gone)
	}
	s.defMu.Unlock()

	if err == nil {
		err = s.SyncDefinitions()
	}
	if err != nil {
		// no action of the user fails for it: the next change tries again
		logger.Error("the copy of the VM definitions could not be brought up to date", zap.Error(err))
	}
}

// definitionsEvery is the pass RunDefinitions takes when nothing asked for one.
var definitionsEvery = 10 * time.Minute

// RunDefinitions keeps the copy of the definitions up to date until ctx is done.
func (s *VMs) RunDefinitions(ctx context.Context) {
	// what another process changes in libvirt (an address, an autostart) raises no event here
	every := time.NewTicker(definitionsEvery)
	defer every.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.defQueue:
		case <-every.C:
		}
		s.definitionsPass()
	}
}
