// Package hostpci reads the host's graphics cards from /sys/bus/pci/devices and
// the IOMMU groups they sit in, to say whether a card can be given to a VM.
package hostpci

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const (
	SysPCI   = "/sys/bus/pci/devices"
	SysIOMMU = "/sys/kernel/iommu_groups"
)

// Function is one PCI function of a device (a card's audio chip is another one).
type Function struct {
	Address string // "0000:01:00.1"
	Class   string // "0x040300"
	Driver  string // "" if none
}

// Card is a graphics card of the host, with what shares its IOMMU groups.
type Card struct {
	Address            string // the display function's address, "0000:01:00.0"
	VendorID, DeviceID string // 4 hex digits, no 0x
	Vendor, Name       string // "nvidia", "NVIDIA GPU (10de:2206)"; as AppManagement's pkg/gpu
	Driver             string
	Group              int        // -1 when the device has no iommu_group link
	BootDisplay        bool       // boot_vga == 1
	Functions          []Function // every function of the same domain:bus:slot, the card's own first
	Strangers          []Function // group members that are neither a function of this card nor a PCI bridge
}

var vendors = map[string][2]string{
	"0x8086": {"intel", "Intel GPU"},
	"0x1002": {"amd", "AMD GPU"},
	"0x10de": {"nvidia", "NVIDIA GPU"},
}

var addressRE = regexp.MustCompile(`^[0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-7]$`)

// ValidAddress says whether s is a PCI address, which is all a caller may pass on to virsh.
func ValidAddress(s string) bool { return addressRE.MatchString(s) }

// NodeDeviceName is the libvirt node device of a PCI address.
func NodeDeviceName(address string) string {
	return "pci_" + strings.NewReplacer(":", "_", ".", "_").Replace(address)
}

// Blocker says why the card cannot be given to a VM: "" when it can, else
// "iommu_off", "group_shared" or "only_card", in that order. cards is how many
// graphics cards the host has: the last one is the host's own display.
func (c Card) Blocker(iommu bool, cards int) string {
	switch {
	case !iommu || c.Group < 0:
		return "iommu_off"
	case len(c.Strangers) > 0:
		return "group_shared"
	case cards < 2:
		return "only_card"
	}
	return ""
}

// List reads the cards under sysPCI and their groups under sysIOMMU. iommu is
// true when sysIOMMU holds at least one group. A missing folder gives no card
// and false, never an error.
func List(sysPCI, sysIOMMU string) (cards []Card, iommu bool) {
	groups, _ := os.ReadDir(sysIOMMU)
	iommu = len(groups) > 0

	devs, _ := os.ReadDir(sysPCI) // sorted by address
	for _, d := range devs {
		dir := filepath.Join(sysPCI, d.Name())
		// one card per domain:bus:slot: a second display function (sorted after the first) is a function of it
		slot := d.Name()[:len(d.Name())-1]
		if !strings.HasPrefix(read(dir, "class"), "0x03") || (len(cards) > 0 && strings.HasPrefix(cards[len(cards)-1].Address, slot)) {
			continue
		}

		// as AppManagement's pkg/gpu: another vendor's display device is a server board's BMC chip
		// (Matrox, ASPEED) or an emulated screen, the box's console and no card for a VM
		v, ok := vendors[read(dir, "vendor")]
		if !ok {
			continue
		}
		vendor, label := v[0], v[1]
		c := Card{
			Address:     d.Name(),
			VendorID:    strings.TrimPrefix(read(dir, "vendor"), "0x"),
			DeviceID:    strings.TrimPrefix(read(dir, "device"), "0x"),
			Vendor:      vendor,
			Driver:      link(dir, "driver"),
			Group:       -1,
			BootDisplay: read(dir, "boot_vga") == "1",
		}
		c.Name = fmt.Sprintf("%s (%s:%s)", label, c.VendorID, c.DeviceID)
		if n, err := strconv.Atoi(link(dir, "iommu_group")); err == nil {
			c.Group = n
		}

		// the card's own function first, then its siblings in address order
		c.Functions = append(c.Functions, function(sysPCI, d.Name()))
		for _, o := range devs {
			if o.Name() != d.Name() && strings.HasPrefix(o.Name(), slot) {
				c.Functions = append(c.Functions, function(sysPCI, o.Name()))
			}
		}

		// every function goes to the VM with the card, so every function's group counts;
		// a group that cannot be read leaves the isolation unknown (Group -1)
		seen := map[string]bool{}
		for _, f := range c.Functions {
			n, err := strconv.Atoi(link(filepath.Join(sysPCI, f.Address), "iommu_group"))
			members, rerr := os.ReadDir(filepath.Join(sysIOMMU, strconv.Itoa(n), "devices"))
			if err != nil || rerr != nil || len(members) == 0 {
				c.Group = -1
				break
			}
			names := make([]string, 0, len(members))
			for _, m := range members {
				names = append(names, m.Name())
			}
			sort.Strings(names)
			for _, name := range names {
				s := function(sysPCI, name)
				if strings.HasPrefix(name, slot) || seen[name] || strings.HasPrefix(s.Class, "0x0604") || strings.HasPrefix(s.Class, "0x0600") {
					continue
				}
				seen[name] = true
				c.Strangers = append(c.Strangers, s) // an unreadable class counts as a stranger: the safe side
			}
		}

		cards = append(cards, c)
	}
	return cards, iommu
}

func function(sysPCI, address string) Function {
	dir := filepath.Join(sysPCI, address)
	return Function{Address: address, Class: read(dir, "class"), Driver: link(dir, "driver")}
}

func link(dir, name string) string {
	target, err := os.Readlink(filepath.Join(dir, name))
	if err != nil {
		return ""
	}
	return filepath.Base(target)
}

func read(dir, name string) string {
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(string(b)))
}
