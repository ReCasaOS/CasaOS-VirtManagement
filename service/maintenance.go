package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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
}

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

		record := maintenanceRecord{Running: []string{}}
		for _, dom := range domains {
			if state, _, err := l.DomainGetState(dom, 0); err == nil && up(golibvirt.DomainState(state)) {
				record.Running = append(record.Running, uuidString(dom.UUID))
			}
		}

		data, err := json.Marshal(record)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(maintenanceFile()), 0o755); err != nil {
			return err
		}
		// whole or not at all: a half-written record would start nothing again
		tmp := maintenanceFile() + ".tmp"
		if err := os.WriteFile(tmp, data, 0o600); err != nil {
			return err
		}
		if err := os.Rename(tmp, maintenanceFile()); err != nil {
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
			if ask {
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
// are shut off are started (the ones libvirt started by itself at boot are left alone), and
// the record goes. It gives the VMs that could not be started, which are only told: an error
// is libvirt not answering, and the caller tries again. Called with no record, it does nothing.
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
		logger.Error("the record of the maintenance cannot be read: no VM is started again", zap.Error(err))
	}

	failed := []string{}
	for _, text := range record.Running {
		id, err := uuid.Parse(text)
		if err != nil {
			continue
		}
		dom, err := l.DomainLookupByUUID(golibvirt.UUID(id))
		if err == nil {
			var state int32
			if state, _, err = l.DomainGetState(dom, 0); err == nil && golibvirt.DomainState(state) == golibvirt.DomainShutoff {
				err = l.DomainCreate(dom)
			}
		}
		if err != nil {
			if !libvirt.IsNotFound(err) {
				logger.Error("a VM could not be started again after the maintenance", zap.String("vm", text), zap.Error(err))
			}
			failed = append(failed, text)
		}
	}

	if err := os.Remove(maintenanceFile()); err != nil {
		return nil, err
	}

	return failed, nil
}
