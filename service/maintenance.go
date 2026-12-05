package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/ReCasaOS/CasaOS-VirtManagement/pkg/config"
	"github.com/ReCasaOS/CasaOS-VirtManagement/pkg/libvirt"
	golibvirt "github.com/digitalocean/go-libvirt"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// The maintenance of the module around an upgrade of the operating system, which the core
// asks for (the manifest's os_upgrade): prepare shuts every VM down by ACPI, status says
// whether they are all off, and resume starts again the ones that were running. No VM is
// ever forced off: one that does not shut down keeps the module "preparing", and the core
// gives the upgrade up when its time is over. Which VMs were running is written to a file
// before the first one is asked to stop, so that the module, which the core stops once it
// is ready, and the machine, which restarts, both find it again.

// The states of the maintenance, as status says them.
const (
	MaintenancePreparing = "preparing"
	MaintenanceReady     = "ready"
	MaintenanceFailed    = "failed"
)

var (
	// maintenancePoll is how long the VMs are left between two looks.
	maintenancePoll = 2 * time.Second
	// maintenanceAgain is how often a VM that is still up is asked again to shut down: a
	// guest that was booting, or showing a dialog, missed the first press of the button.
	maintenanceAgain = 30 * time.Second
)

type maintenance struct {
	mu     sync.Mutex
	state  string
	detail string
	cancel context.CancelFunc
}

type maintenanceRecord struct {
	Running []string `json:"running"`
	// Boot is the boot of the machine the VMs were asked to shut down in: after a restart, a VM that runs was started by libvirt and is not on its way down.
	Boot string `json:"boot"`
	// ResumingSince is when resume was first called: what cannot be started is given up after a while.
	ResumingSince time.Time `json:"resuming_since"`
}

var (
	// maintenanceSettle is how long, in the boot it was asked to shut down in, a VM that is still up is waited for at resume: it may be on its way down, and is started again when it is off.
	maintenanceSettle = 3 * time.Minute
	// maintenanceGiveUp is how long a VM that libvirt will not start is tried again for. The core tells the owner before that.
	maintenanceGiveUp = 6 * time.Minute
	// bootID names this boot of the machine; "" when the kernel does not say.
	bootID = func() string {
		data, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
		return strings.TrimSpace(string(data))
	}
)

// writeRecord writes the record whole or not at all, and on the disk before it has its name: a power cut must not leave an empty one, which would start nothing again.
func writeRecord(record maintenanceRecord) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(maintenanceFile()), 0o755); err != nil {
		return err
	}
	tmp := maintenanceFile() + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, maintenanceFile())
}

// InMaintenance says whether the module is preparing for, or ready for, an upgrade of the operating system: no VM is started or created meanwhile.
func (s *VMs) InMaintenance() bool {
	s.maint.mu.Lock()
	defer s.maint.mu.Unlock()

	return s.maint.state != ""
}

var errMaintenance = fmt.Errorf("%w: the machine is getting ready for an upgrade of the operating system", ErrConflict)

func maintenanceFile() string { return filepath.Join(config.StatsInfo.Path, "maintenance.json") }

// PrepareMaintenance starts shutting the VMs down, and returns at once. Asked again while it
// is at it, it does nothing; asked again after a first time whose record is still there (the
// upgrade was refused and is tried again before resume was called), it keeps that record:
// the VMs that were running then are the ones to start again.
func (s *VMs) PrepareMaintenance() error {
	m := &s.maint
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.state == MaintenancePreparing {
		return nil
	}

	l, err := s.conn.Get()
	if err != nil {
		return err
	}

	s.mu.Lock()
	creating := len(s.creating)
	s.mu.Unlock()
	if creating > 0 {
		return fmt.Errorf("%w: a VM is still being created", ErrConflict)
	}

	if _, err := os.Stat(maintenanceFile()); errors.Is(err, fs.ErrNotExist) {
		domains, _, err := l.ConnectListAllDomains(1, 0)
		if err != nil {
			return err
		}

		record := maintenanceRecord{Running: []string{}, Boot: bootID()}
		for _, dom := range domains {
			if state, _, err := l.DomainGetState(dom, 0); err == nil && up(golibvirt.DomainState(state)) {
				record.Running = append(record.Running, uuidString(dom.UUID))
			}
		}
		if err := writeRecord(record); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(s.ctx)
	m.state, m.detail, m.cancel = MaintenancePreparing, "", cancel

	go s.shutDownAll(ctx)

	return nil
}

// up says whether a domain in this state has a guest to shut down.
func up(state golibvirt.DomainState) bool {
	return state != golibvirt.DomainShutoff && state != golibvirt.DomainCrashed
}

// shutDownAll asks every VM that is up to shut down, again every maintenanceAgain, until none
// is up (ready), libvirt stops answering (failed), or ctx ends (resume was called).
func (s *VMs) shutDownAll(ctx context.Context) {
	m := &s.maint
	end := func(state, detail string) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if ctx.Err() == nil {
			m.state, m.detail = state, detail
		}
	}

	var asked time.Time
	for {
		l, err := s.conn.Get()
		if err != nil {
			end(MaintenanceFailed, "libvirt does not answer")
			return
		}

		domains, _, err := l.ConnectListAllDomains(1, 0)
		if err != nil {
			end(MaintenanceFailed, "libvirt does not list the VMs")
			return
		}

		ask := time.Since(asked) >= maintenanceAgain
		left := 0
		for _, dom := range domains {
			state, _, err := l.DomainGetState(dom, 0)
			if err != nil || !up(golibvirt.DomainState(state)) {
				continue
			}
			left++
			if ask && ctx.Err() == nil { // resume may have been called meanwhile: nothing more is asked to stop
				if golibvirt.DomainState(state) == golibvirt.DomainPaused {
					// a frozen guest does not see the power button
					_ = l.DomainResume(dom)
				}
				if err := l.DomainShutdown(dom); err != nil {
					logger.Info("a VM could not be asked to shut down for the maintenance", zap.String("vm", uuidString(dom.UUID)), zap.Error(err))
				}
			}
		}
		if left == 0 {
			end(MaintenanceReady, "")
			return
		}
		if ask {
			asked = time.Now()
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(maintenancePoll):
		}
	}
}

// MaintenanceStatus is where the preparation is. A module that was not asked to prepare, or
// was restarted since, says failed: the core then gives the upgrade up and calls resume.
func (s *VMs) MaintenanceStatus() (state, detail string) {
	m := &s.maint
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.state == "" {
		return MaintenanceFailed, "the module was not asked to prepare"
	}

	return m.state, m.detail
}

// ResumeMaintenance ends the maintenance: the VMs that were running when it was prepared and
// are shut off are started (the ones libvirt started by itself at boot are left alone). It
// gives the VMs that were deleted since. It answers with an error, and keeps the record, while
// a VM is not as it was: one that is still up in the boot it was asked to shut down in (it may
// be on its way down) is waited for for maintenanceSettle, and one that libvirt will not start
// is tried again for maintenanceGiveUp; the caller tries again. Called with no record, it does nothing.
func (s *VMs) ResumeMaintenance() ([]string, error) {
	m := &s.maint
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.cancel != nil {
		m.cancel()
	}
	m.state, m.detail, m.cancel = "", "", nil

	data, err := os.ReadFile(maintenanceFile())
	if errors.Is(err, fs.ErrNotExist) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}

	l, err := s.conn.Get()
	if err != nil {
		return nil, err
	}

	var record maintenanceRecord
	if err := json.Unmarshal(data, &record); err != nil {
		// kept: which VMs ran is not known, and the caller is the one who can say so
		return nil, fmt.Errorf("the record of the maintenance cannot be read: %w", err)
	}
	if record.ResumingSince.IsZero() {
		record.ResumingSince = time.Now().UTC()
	}
	since := time.Since(record.ResumingSince)
	sameBoot := record.Boot != "" && record.Boot == bootID()

	gone, left := []string{}, []string{}
	for _, text := range record.Running {
		id, err := uuid.Parse(text)
		if err != nil {
			continue
		}
		dom, err := l.DomainLookupByUUID(golibvirt.UUID(id))
		if libvirt.IsNotFound(err) {
			gone = append(gone, text)
			continue
		}
		var state int32
		if err == nil {
			state, _, err = l.DomainGetState(dom, 0)
		}
		switch {
		case err != nil:
		case golibvirt.DomainState(state) == golibvirt.DomainShutoff:
			var d libvirt.Domain
			if d, err = definition(l, dom); err == nil {
				err = s.startDomain(l, dom, d)
			}
		case sameBoot && since < maintenanceSettle:
			left = append(left, text)
			continue
		default:
			// up, and not on its way down any more: as it was
			continue
		}
		if err != nil {
			if since < maintenanceGiveUp {
				left = append(left, text)
				continue
			}
			logger.Error("a VM could not be started again after the maintenance, and is given up", zap.String("vm", text), zap.Error(err))
		}
	}

	if len(left) > 0 {
		record.Running = left
		if err := writeRecord(record); err != nil {
			return nil, err
		}

		return nil, fmt.Errorf("%w: %d VM(s) are not running again yet", ErrConflict, len(left))
	}

	if err := os.Remove(maintenanceFile()); err != nil {
		return nil, err
	}

	return gone, nil
}
