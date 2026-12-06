package hostpci

import (
	"os"
	"path/filepath"
	"testing"
)

// fake builds a sysfs under a temp dir from path → content; a content starting
// with "->" makes the path a symlink to the rest, a path ending in / a folder.
func fake(t *testing.T, files map[string]string) (pci, iommu string) {
	t.Helper()
	root := t.TempDir()
	for p, c := range files {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		switch {
		case len(c) > 2 && c[:2] == "->":
			if err := os.Symlink(c[2:], full); err != nil {
				t.Skipf("no symlinks here: %v", err)
			}
		case p[len(p)-1] == '/':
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

// nvidia is a card with its audio function, both in group 14.
func nvidia() map[string]string {
	return map[string]string{
		"pci/0000:01:00.0/class":         "0x030000",
		"pci/0000:01:00.0/vendor":        "0x10de",
		"pci/0000:01:00.0/device":        "0x2206",
		"pci/0000:01:00.0/driver":        "->../../../bus/pci/drivers/nvidia",
		"pci/0000:01:00.0/iommu_group":   "->../../../kernel/iommu_groups/14",
		"pci/0000:01:00.1/class":         "0x040300",
		"pci/0000:01:00.1/vendor":        "0x10de",
		"pci/0000:01:00.1/device":        "0x1aef",
		"pci/0000:01:00.1/iommu_group":   "->../../../kernel/iommu_groups/14",
		"iommu/14/devices/0000:01:00.0/": "",
		"iommu/14/devices/0000:01:00.1/": "",
	}
}

func with(m map[string]string, extra map[string]string) map[string]string {
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func TestListNoSysfs(t *testing.T) {
	cards, iommu := List(filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b"))
	if cards != nil || iommu {
		t.Fatalf("got %v, %v", cards, iommu)
	}
}

func TestListIOMMUOff(t *testing.T) {
	pci, io := fake(t, map[string]string{
		"pci/0000:01:00.0/class":  "0x030000",
		"pci/0000:01:00.0/vendor": "0x10de",
		"pci/0000:01:00.0/device": "0x2206",
		"iommu/":                  "",
	})
	cards, iommu := List(pci, io)
	if iommu || len(cards) != 1 {
		t.Fatalf("got %v, %v", cards, iommu)
	}
	c := cards[0]
	if c.Group != -1 || c.Blocker(false, 2) != "iommu_off" {
		t.Fatalf("group %d, blocker %q", c.Group, c.Blocker(false, 2))
	}
	if c.Vendor != "nvidia" || c.Name != "NVIDIA GPU (10de:2206)" || c.VendorID != "10de" || c.DeviceID != "2206" {
		t.Fatalf("got %+v", c)
	}
}

func TestCardWithAudio(t *testing.T) {
	pci, io := fake(t, nvidia())
	cards, iommu := List(pci, io)
	if !iommu || len(cards) != 1 {
		t.Fatalf("got %v, %v", cards, iommu)
	}
	c := cards[0]
	if c.Group != 14 || c.Driver != "nvidia" || c.Address != "0000:01:00.0" {
		t.Fatalf("got %+v", c)
	}
	if len(c.Functions) != 2 || c.Functions[0].Address != "0000:01:00.0" ||
		c.Functions[1].Address != "0000:01:00.1" || c.Functions[1].Class != "0x040300" {
		t.Fatalf("functions %+v", c.Functions)
	}
	if len(c.Strangers) != 0 || c.Blocker(true, 2) != "" {
		t.Fatalf("strangers %+v, blocker %q", c.Strangers, c.Blocker(true, 2))
	}
}

func TestGroupShared(t *testing.T) {
	pci, io := fake(t, with(nvidia(), map[string]string{
		"pci/0000:00:14.0/class":         "0x0c0330",
		"iommu/14/devices/0000:00:14.0/": "",
	}))
	c, _ := List(pci, io)
	if len(c[0].Strangers) != 1 || c[0].Strangers[0].Address != "0000:00:14.0" {
		t.Fatalf("strangers %+v", c[0].Strangers)
	}
	if got := c[0].Blocker(true, 2); got != "group_shared" {
		t.Fatalf("blocker %q", got)
	}
}

func TestBridgeInGroupIsNotAStranger(t *testing.T) {
	pci, io := fake(t, with(nvidia(), map[string]string{
		"pci/0000:00:01.0/class":         "0x060400",
		"iommu/14/devices/0000:00:01.0/": "",
	}))
	c, _ := List(pci, io)
	if len(c[0].Strangers) != 0 {
		t.Fatalf("strangers %+v", c[0].Strangers)
	}
}

func TestOnlyCard(t *testing.T) {
	c := Card{Group: 14}
	if got := c.Blocker(true, 1); got != "only_card" {
		t.Fatalf("got %q", got)
	}
	if got := c.Blocker(false, 1); got != "iommu_off" {
		t.Fatalf("got %q", got)
	}
}

func TestBootDisplayAndNoDriver(t *testing.T) {
	pci, io := fake(t, map[string]string{
		"pci/0000:00:02.0/class":    "0x030000",
		"pci/0000:00:02.0/vendor":   "0x8086",
		"pci/0000:00:02.0/device":   "0x4680",
		"pci/0000:00:02.0/boot_vga": "1",
	})
	c, _ := List(pci, io)
	if !c[0].BootDisplay || c[0].Driver != "" || c[0].Vendor != "intel" || c[0].Name != "Intel GPU (8086:4680)" {
		t.Fatalf("got %+v", c[0])
	}
}

func TestAServerBoardDisplayChipIsNoCard(t *testing.T) {
	// the display chip of a server board's BMC (Matrox G200eW) is the box's console, not a card for a VM
	pci, io := fake(t, map[string]string{
		"pci/0000:03:03.0/class":    "0x030000",
		"pci/0000:03:03.0/vendor":   "0x102b",
		"pci/0000:03:03.0/device":   "0x0532",
		"pci/0000:03:03.0/boot_vga": "1",
	})
	if c, _ := List(pci, io); len(c) != 0 {
		t.Fatalf("got %+v, want no card", c)
	}
}

func TestNodeDeviceName(t *testing.T) {
	if got := NodeDeviceName("0000:01:00.0"); got != "pci_0000_01_00_0" {
		t.Fatal(got)
	}
}

func TestValidAddress(t *testing.T) {
	for s, want := range map[string]bool{"0000:01:00.0": true, "01:00.0": false, "0000:01:00.8": false, "../x": false} {
		if ValidAddress(s) != want {
			t.Errorf("%q: want %v", s, want)
		}
	}
}

func TestGroupUnreadable(t *testing.T) {
	m := nvidia()
	delete(m, "iommu/14/devices/0000:01:00.0/")
	delete(m, "iommu/14/devices/0000:01:00.1/")
	m["iommu/15/devices/0000:00:14.0/"] = "" // iommu is on, group 14 is missing
	pci, io := fake(t, m)
	c, iommu := List(pci, io)
	if !iommu || c[0].Group != -1 || c[0].Blocker(true, 2) != "iommu_off" {
		t.Fatalf("got %+v", c[0])
	}
}

func TestSiblingFunctionInOtherGroup(t *testing.T) {
	m := with(nvidia(), map[string]string{
		"pci/0000:01:00.1/iommu_group":   "->../../../kernel/iommu_groups/15",
		"pci/0000:00:14.0/class":         "0x0c0330",
		"iommu/15/devices/0000:01:00.1/": "",
		"iommu/15/devices/0000:00:14.0/": "",
	})
	delete(m, "iommu/14/devices/0000:01:00.1/")
	pci, io := fake(t, m)
	c, _ := List(pci, io)
	if len(c[0].Strangers) != 1 || c[0].Strangers[0].Address != "0000:00:14.0" || c[0].Blocker(true, 2) != "group_shared" {
		t.Fatalf("got %+v", c[0])
	}
}

func TestUnknownGroupBlocks(t *testing.T) {
	if got := (Card{Group: -1}).Blocker(true, 2); got != "iommu_off" {
		t.Fatal(got)
	}
}

// A second display-class function of a card is a function of it, not a card.
func TestSecondDisplayFunctionIsNotACard(t *testing.T) {
	m := nvidia()
	m["pci/0000:01:00.1/class"] = "0x030200"
	pci, io := fake(t, m)
	cards, _ := List(pci, io)
	if len(cards) != 1 || cards[0].Address != "0000:01:00.0" || len(cards[0].Functions) != 2 {
		t.Fatalf("got %+v", cards)
	}
}

// A device in the groups of two functions of the card is one stranger.
func TestStrangerCountedOnce(t *testing.T) {
	m := with(nvidia(), map[string]string{
		"pci/0000:01:00.1/iommu_group":   "->../../../kernel/iommu_groups/15",
		"pci/0000:00:14.0/class":         "0x0c0330",
		"iommu/14/devices/0000:00:14.0/": "",
		"iommu/15/devices/0000:01:00.1/": "",
		"iommu/15/devices/0000:00:14.0/": "",
	})
	delete(m, "iommu/14/devices/0000:01:00.1/")
	pci, io := fake(t, m)
	c, _ := List(pci, io)
	if len(c[0].Strangers) != 1 || c[0].Strangers[0].Address != "0000:00:14.0" {
		t.Fatalf("strangers %+v", c[0].Strangers)
	}
}

// A sibling function without a group link leaves the isolation unknown.
func TestSiblingWithoutGroupLink(t *testing.T) {
	m := nvidia()
	delete(m, "pci/0000:01:00.1/iommu_group")
	pci, io := fake(t, m)
	c, iommu := List(pci, io)
	if !iommu || c[0].Group != -1 || c[0].Blocker(true, 2) != "iommu_off" {
		t.Fatalf("got %+v", c[0])
	}
}
