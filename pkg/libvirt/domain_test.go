package libvirt

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite the golden files")

func golden(t *testing.T, name, got string) {
	t.Helper()

	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if got != string(want) {
		t.Errorf("%s differs from the golden file; run go test -update to rewrite it if the change is intended\n%s", name, got)
	}
}

func TestBuildDomainXML(t *testing.T) {
	cases := map[string]DomainSpec{
		"domain_uefi_iso.xml": {
			Name: "1a2b3c4d", Title: `Alpine <test> & "more"`, VCPUs: 2, MemoryMiB: 1024,
			Firmware: FirmwareUEFI, DiskPath: "/DATA/VM/1a2b3c4d.qcow2", ISOPath: "/DATA/VM/iso/alpine.iso",
			NIC: NIC{Type: NICNetwork, Source: "default"}, Arch: "x86_64",
		},
		"domain_bios_disk.xml": {
			Name: "deadbeef", Title: "Home Assistant", VCPUs: 1, MemoryMiB: 512,
			Firmware: FirmwareBIOS, DiskPath: "/DATA/VM/deadbeef.qcow2",
			NIC: NIC{Type: NICNetwork, Source: "default"}, Arch: "x86_64",
		},
		"domain_uefi_arm64.xml": {
			Name: "0badcafe", Title: "arm", VCPUs: 4, MemoryMiB: 4096,
			Firmware: FirmwareUEFI, DiskPath: "/DATA/VM/0badcafe.qcow2",
			NIC: NIC{Type: NICNetwork, Source: "default"}, Arch: "aarch64",
		},
	}

	for name, spec := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := BuildDomainXML(spec)
			if err != nil {
				t.Fatal(err)
			}
			golden(t, name, got)
			// the host half of the guest agent, which a snapshot freezes the guest's file systems through
			if !strings.Contains(got, `<channel type="unix">`) || !strings.Contains(got, `<target type="virtio" name="org.qemu.guest_agent.0">`) {
				t.Errorf("no guest agent channel:\n%s", got)
			}

			d, err := ParseDomainXML(got)
			if err != nil {
				t.Fatal(err)
			}

			if d.Name != spec.Name || d.Title != spec.Title || d.VCPUs != spec.VCPUs || d.MemoryMiB != spec.MemoryMiB {
				t.Errorf("round trip: got %+v", d)
			}
			if d.UEFI != (spec.Firmware == FirmwareUEFI) {
				t.Errorf("round trip: UEFI = %v", d.UEFI)
			}
			if len(d.Disks) != 1 || d.Disks[0] != (Disk{Path: spec.DiskPath, Target: BootDiskTarget}) || !d.HasCDROM || d.CDROM != spec.ISOPath || !d.VNC {
				t.Errorf("round trip: devices %+v", d)
			}
			if d.Metadata == nil || len(d.Metadata.Volumes) != 1 || d.Metadata.Volumes[0] != spec.DiskPath || d.Metadata.Firmware != spec.Firmware {
				t.Errorf("round trip: metadata %+v", d.Metadata)
			}
		})
	}
}

func TestBuildDomainXMLRefusesBIOSOnArm(t *testing.T) {
	if _, err := BuildDomainXML(DomainSpec{Firmware: FirmwareBIOS, Arch: "aarch64"}); err == nil {
		t.Fatal("expected an error")
	}
}

func TestBuildCDROMXML(t *testing.T) {
	got, err := BuildCDROMXML("/DATA/VM/iso/a'b.iso", 1)
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "cdrom_insert.xml", got)

	got, err = BuildCDROMXML("", 0)
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "cdrom_eject.xml", got)
}

// A live domain as libvirt 12 returns it (trimmed), with the metadata written
// back under libvirt's own prefix and the VNC socket filled in.
const liveDomainXML = `<domain type='kvm' id='3'>
  <name>1a2b3c4d</name>
  <uuid>bc7e04a8-f296-4d64-bba0-48ce9c0849b6</uuid>
  <title>Alpine</title>
  <metadata>
    <casaos:vm xmlns:casaos="https://recasaos.github.io/xmlns/vm/1">
      <casaos:volume>/DATA/VM/1a2b3c4d.qcow2</casaos:volume>
      <casaos:firmware>uefi</casaos:firmware>
    </casaos:vm>
  </metadata>
  <memory unit='KiB'>1048576</memory>
  <vcpu placement='static'>2</vcpu>
  <os>
    <type arch='x86_64' machine='pc-q35-10.2'>hvm</type>
    <loader readonly='yes' type='pflash' format='raw'>/usr/share/OVMF/OVMF_CODE_4M.fd</loader>
  </os>
  <devices>
    <disk type='file' device='disk'><source file='/DATA/VM/1a2b3c4d.qcow2'/><target dev='vda' bus='virtio'/></disk>
    <disk type='file' device='cdrom'><target dev='sda' bus='sata'/><readonly/></disk>
    <graphics type='vnc' socket='/var/lib/libvirt/qemu/domain-3-1a2b3c4d/vnc.sock'>
      <listen type='socket' socket='/var/lib/libvirt/qemu/domain-3-1a2b3c4d/vnc.sock'/>
    </graphics>
  </devices>
</domain>`

func TestBuildDiskXML(t *testing.T) {
	got, err := BuildDiskXML("/DATA/VM/1a2b3c4d-1.qcow2", "vdb")
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "disk_attach.xml", got)
}

func TestBuildMetadataXML(t *testing.T) {
	m := Metadata{Volumes: []string{"/DATA/VM/1a2b3c4d.qcow2", "/DATA/VM/1a2b3c4d-1.qcow2"}, Firmware: FirmwareUEFI}

	got, err := BuildMetadataXML(m)
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "metadata.xml", got)

	// libvirt stores it in the namespace it is given, with that prefix
	stored := strings.NewReplacer("<vm>", `<casaos:vm xmlns:casaos="`+MetadataNamespace+`">`, "</vm>", "</casaos:vm>",
		"<volume>", "<casaos:volume>", "</volume>", "</casaos:volume>",
		"<firmware>", "<casaos:firmware>", "</firmware>", "</casaos:firmware>").Replace(got)
	d, err := ParseDomainXML("<domain><metadata>" + stored + "</metadata></domain>")
	if err != nil {
		t.Fatal(err)
	}
	if d.Metadata == nil || !slices.Equal(d.Metadata.Volumes, m.Volumes) || d.Metadata.Firmware != m.Firmware {
		t.Errorf("round trip: metadata %+v", d.Metadata)
	}
}

func TestParseLiveDomainXML(t *testing.T) {
	d, err := ParseDomainXML(liveDomainXML)
	if err != nil {
		t.Fatal(err)
	}

	if d.UUID != "bc7e04a8-f296-4d64-bba0-48ce9c0849b6" || d.MemoryMiB != 1024 || d.VCPUs != 2 || !d.UEFI {
		t.Errorf("got %+v", d)
	}
	if !d.HasCDROM || d.CDROM != "" {
		t.Errorf("empty CD-ROM: got HasCDROM=%v CDROM=%q", d.HasCDROM, d.CDROM)
	}
	if d.VNCSocket != "/var/lib/libvirt/qemu/domain-3-1a2b3c4d/vnc.sock" {
		t.Errorf("VNC socket %q", d.VNCSocket)
	}
	if d.Metadata == nil || d.Metadata.Firmware != "uefi" {
		t.Errorf("metadata %+v", d.Metadata)
	}
	if disk, ok := d.DiskByTarget("vda"); !ok || disk.Path != "/DATA/VM/1a2b3c4d.qcow2" {
		t.Errorf("DiskByTarget(vda) = %+v, %v", disk, ok)
	}
	if _, ok := d.DiskByTarget("sda"); ok {
		t.Error("DiskByTarget(sda) found the empty CD-ROM drive")
	}
}

func TestNextDiskTarget(t *testing.T) {
	cases := []struct {
		targets []string
		want    string
	}{
		{[]string{"vda", "sda"}, "vdb"},
		{[]string{"vda", "vdb", "vdd", "sda"}, "vdc"},
		{[]string{"hda"}, "vdb"}, // vda is left to the boot disk of a CasaOS VM
	}

	for _, tc := range cases {
		got, err := Domain{Targets: tc.targets}.NextDiskTarget()
		if err != nil || got != tc.want {
			t.Errorf("%v: got %q, %v, want %q", tc.targets, got, err, tc.want)
		}
	}

	var all []string
	for c := 'a'; c <= 'z'; c++ {
		all = append(all, "vd"+string(c))
	}
	if _, err := (Domain{Targets: all}).NextDiskTarget(); err == nil {
		t.Error("expected an error with every target taken")
	}
}

func TestParseForeignDomainXML(t *testing.T) {
	d, err := ParseDomainXML(`<domain type='kvm'><name>win</name><uuid>x</uuid><memory>2097152</memory><vcpu>2</vcpu><os><type>hvm</type></os>
		<devices><disk type='block' device='disk'><source dev='/dev/sdb'/></disk></devices></domain>`)
	if err != nil {
		t.Fatal(err)
	}

	if d.Metadata != nil || d.UEFI || d.VNC || len(d.Disks) != 0 || d.MemoryMiB != 2048 {
		t.Errorf("got %+v", d)
	}
}

func TestParseDomainDescription(t *testing.T) {
	d, err := ParseDomainXML(`<domain type='kvm'><name>web</name><title>Web</title><description>the shop</description></domain>`)
	if err != nil || d.Title != "Web" || d.Description != "the shop" {
		t.Errorf("%+v %v", d, err)
	}
}

func TestParseVCPUCurrent(t *testing.T) {
	d, err := ParseDomainXML(`<domain><name>a</name><vcpu current='2'>4</vcpu></domain>`)
	if err != nil {
		t.Fatal(err)
	}
	if d.VCPUs != 2 {
		t.Errorf("VCPUs = %d, want the current count 2", d.VCPUs)
	}
}

func TestBuildPoolAndVolumeXML(t *testing.T) {
	pool, err := BuildPoolXML(PoolName, "/DATA/VM")
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "pool.xml", pool)

	vol, err := BuildVolumeXML("1a2b3c4d.qcow2", 32<<30)
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "volume.xml", vol)
}

func TestCDROMBootOrder(t *testing.T) {
	d, err := ParseDomainXML(`<domain><devices><disk type='file' device='cdrom'><source file='/DATA/VM/iso/a.iso'/><target dev='sda' bus='sata'/><boot order='1'/></disk></devices></domain>`)
	if err != nil {
		t.Fatal(err)
	}
	if !d.HasCDROM || d.CDROM != "/DATA/VM/iso/a.iso" || d.CDROMBoot != 1 {
		t.Errorf("CD-ROM %v %q boot %d", d.HasCDROM, d.CDROM, d.CDROMBoot)
	}
}

func TestUSBHostdev(t *testing.T) {
	got, err := BuildUSBHostdevXML(USBDevice{Vendor: "174f", Product: "244c"})
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "hostdev_usb.xml", got)

	d, err := ParseDomainXML("<domain><devices>" + got + `<hostdev mode='subsystem' type='pci'><source><address domain='0' bus='1' slot='0' function='0'/></source></hostdev></devices></domain>`)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.USB) != 1 || d.USB[0] != (USBDevice{Vendor: "174f", Product: "244c"}) {
		t.Errorf("USB %+v", d.USB)
	}
	// no managed="no": the owner's own device, not a card, but held all the same
	if len(d.GPUs) != 0 || len(d.PCIFunctions) != 0 || !slices.Equal(d.PCIHostAddresses, []string{"0000:01:00.0"}) {
		t.Errorf("GPUs %+v, functions %v, host addresses %v", d.GPUs, d.PCIFunctions, d.PCIHostAddresses)
	}

	if _, err := BuildUSBHostdevXML(USBDevice{Vendor: "zz", Product: "1"}); err == nil {
		t.Error("a bad id should fail")
	}
}

func TestPoolNameFor(t *testing.T) {
	a, b := PoolNameFor("/media/big/VM"), PoolNameFor("/DATA/other")
	if a == b || a != PoolNameFor("/media/big/VM") || len(a) != len(PoolName)+9 {
		t.Errorf("names %q %q", a, b)
	}
}

// libvirt 8.6 to 9.1 refuses a loader type next to firmware='efi' (Debian 12
// has 9.0, CasaOS-VirtManagement#16); the others need it to stay off the SEV build.
func TestBuildDomainXMLLoaderTypeByLibvirt(t *testing.T) {
	for version, want := range map[uint64]bool{
		0: true, 8000000: true, 8005000: true, 8006000: false, 9000000: false, 9001000: false,
		9002000: true, 10000000: true, 12000000: true,
	} {
		got, err := BuildDomainXML(DomainSpec{
			Name: "0badcafe", Title: "t", VCPUs: 1, MemoryMiB: 512, Firmware: FirmwareUEFI,
			DiskPath: "/DATA/VM/0badcafe.qcow2", NIC: NIC{Type: NICNetwork, Source: "default"}, Arch: "x86_64",
			LibvirtVersion: version,
		})
		if err != nil {
			t.Fatal(err)
		}

		if has := strings.Contains(got, `<loader type="pflash">`); has != want {
			t.Errorf("libvirt %d: loader type present %v, want %v", version, has, want)
		}
		if !strings.Contains(got, `firmware="efi"`) || !strings.Contains(got, `name="secure-boot"`) {
			t.Errorf("libvirt %d: firmware autoselection without secure boot is gone from\n%s", version, got)
		}
	}
}

// New VMs ask the balloon for guest memory statistics, or memory/used would
// never have a value. The balloon is already one of the five PCI devices
// pcieRootPorts leaves room for, so it adds no root port, on either arch.
func TestBuildDomainXMLHasBalloonStats(t *testing.T) {
	for _, arch := range []string{"x86_64", "aarch64"} {
		got, err := BuildDomainXML(DomainSpec{
			Name: "0badcafe", Title: "t", VCPUs: 1, MemoryMiB: 512, Firmware: FirmwareUEFI,
			DiskPath: "/DATA/VM/0badcafe.qcow2", NIC: NIC{Type: NICNetwork, Source: "default"}, Arch: arch,
		})
		if err != nil {
			t.Fatal(err)
		}

		if !strings.Contains(got, `<memballoon model="virtio">`+"\n      "+`<stats period="5"></stats>`+"\n    "+`</memballoon>`) {
			t.Errorf("%s: no balloon statistics period in\n%s", arch, got)
		}
		if n := strings.Count(got, `<controller type="pci"`); n != 1+12 || pcieRootPorts != 12 {
			t.Errorf("%s: %d PCI controllers, pcieRootPorts %d", arch, n, pcieRootPorts)
		}
	}
}

func TestPCIHostdev(t *testing.T) {
	got, err := BuildPCIHostdevXML("0000:01:00.0", 6, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "hostdev_pci.xml", got)

	got, err = BuildPCIHostdevXML("0000:01:00.1", 6, 1, true)
	if err != nil {
		t.Fatal(err)
	}
	want := `<hostdev mode="subsystem" type="pci" managed="no"><source><address domain="0x0000" bus="0x01" slot="0x00" function="0x1"></address></source><address type="pci" domain="0x0000" bus="0x06" slot="0x00" function="0x1"></address></hostdev>`
	if got != want {
		t.Errorf("function 1 carries no multifunction: %s", got)
	}
}

func TestBuildPCIHostdevRefusesBadAddress(t *testing.T) {
	for _, host := range []string{"", "01:00.0", "0000:01:00.8", "0000:01:00", "zzzz:01:00.0", "0000:01:00.0 "} {
		if _, err := BuildPCIHostdevXML(host, 6, 0, false); err == nil {
			t.Errorf("%q should fail", host)
		}
	}
	if _, err := BuildPCIHostdevXML("0000:01:00.0", 0, 0, false); err == nil {
		t.Error("guest bus 0 is the root complex")
	}
	if _, err := BuildPCIHostdevXML("0000:01:00.0", 6, 8, false); err == nil {
		t.Error("function 8 does not exist")
	}
}

func TestParsePCIHostdev(t *testing.T) {
	d, err := ParseDomainXML(`<domain><devices>
<hostdev mode='subsystem' type='pci' managed='no'><source><address domain='0x0000' bus='0x01' slot='0x00' function='0x0'/></source><address type='pci' domain='0x0000' bus='0x06' slot='0x00' function='0x0' multifunction='on'/></hostdev>
<hostdev mode='subsystem' type='pci' managed='no'><source><address domain='0x0000' bus='0x01' slot='0x00' function='0x1'/></source><address type='pci' domain='0x0000' bus='0x06' slot='0x00' function='0x1'/></hostdev>
</devices></domain>`)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.GPUs) != 1 || d.GPUs[0].Address != "0000:01:00.0" {
		t.Errorf("GPUs %+v", d.GPUs)
	}
	if !slices.Equal(d.PCIFunctions, []string{"0000:01:00.0", "0000:01:00.1"}) {
		t.Errorf("PCIFunctions %v", d.PCIFunctions)
	}
	if len(d.USB) != 0 {
		t.Errorf("USB %+v", d.USB)
	}
}

// Two cards, one of them a part only (function 1), and a device the owner
// added by hand (managed="yes"): two cards, the hand-added device only held.
func TestParseTwoCardsAndAHandAddedDevice(t *testing.T) {
	d, err := ParseDomainXML(`<domain><devices>
<hostdev mode='subsystem' type='pci' managed='no'><source><address domain='0x0000' bus='0x01' slot='0x00' function='0x0'/></source></hostdev>
<hostdev mode='subsystem' type='pci' managed='no'><source><address domain='0x0000' bus='0x01' slot='0x00' function='0x1'/></source></hostdev>
<hostdev mode='subsystem' type='pci' managed='no'><source><address domain='0x0000' bus='0x02' slot='0x00' function='0x1'/></source></hostdev>
<hostdev mode='subsystem' type='pci' managed='yes'><source><address domain='0x0000' bus='0x03' slot='0x00' function='0x0'/></source></hostdev>
</devices></domain>`)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.GPUs) != 2 || d.GPUs[0].Address != "0000:01:00.0" || d.GPUs[1].Address != "0000:02:00.0" {
		t.Errorf("GPUs %+v", d.GPUs)
	}
	if !slices.Equal(d.PCIFunctions, []string{"0000:01:00.0", "0000:01:00.1", "0000:02:00.1"}) {
		t.Errorf("PCIFunctions %v", d.PCIFunctions)
	}
	if !slices.Equal(d.PCIHostAddresses, []string{"0000:01:00.0", "0000:01:00.1", "0000:02:00.1", "0000:03:00.0"}) {
		t.Errorf("PCIHostAddresses %v", d.PCIHostAddresses)
	}
}

// libvirtLike is a domain as libvirt returns it: every device has its address,
// the root ports sit on the root complex (bus 0), taken lists the ports the
// devices occupy.
func libvirtLike(taken ...int) string {
	var b strings.Builder
	b.WriteString("<domain><devices><controller type='pci' index='0' model='pcie-root'/>")
	for i := 1; i <= pcieRootPorts; i++ {
		fmt.Fprintf(&b, "<controller type='pci' index='%d' model='pcie-root-port'><model name='pcie-root-port'/><address type='pci' domain='0x0000' bus='0x00' slot='0x02' function='0x%x'/></controller>", i, i%8)
	}
	b.WriteString("<disk type='file' device='cdrom'><target dev='sda' bus='sata'/><address type='drive' controller='0' bus='0' target='0' unit='0'/></disk>")
	for _, n := range taken {
		fmt.Fprintf(&b, "<memballoon model='virtio'><address type='pci' domain='0x0000' bus='0x%02x' slot='0x00' function='0x0'/></memballoon>", n)
	}
	b.WriteString("</devices></domain>")
	return b.String()
}

func TestFreeRootPort(t *testing.T) {
	// as libvirt returns it: ports 1-5 and 12 taken, 11 is the highest free
	got, err := FreeRootPort(libvirtLike(1, 2, 3, 4, 5, 12))
	if err != nil || got != 11 {
		t.Errorf("libvirt-style XML: port %d, %v; want 11", got, err)
	}

	// a hostdev's source address is the host's, not a guest bus
	withHostdev := strings.Replace(libvirtLike(), "</devices>", "<hostdev mode='subsystem' type='pci'><source><address domain='0x0000' bus='0x0c' slot='0x00' function='0x0'/></source></hostdev></devices>", 1)
	if got, err := FreeRootPort(withHostdev); err != nil || got != 12 {
		t.Errorf("host source address counted: port %d, %v", got, err)
	}

	// the builder's XML has no addresses: libvirt will give the own devices the
	// lowest ports, so the port returned must be outside the first five
	built, err := BuildDomainXML(DomainSpec{
		Name: "deadbeef", VCPUs: 1, MemoryMiB: 512, Firmware: FirmwareBIOS, DiskPath: "/DATA/VM/deadbeef.qcow2",
		NIC: NIC{Type: NICNetwork, Source: "default"}, Arch: "x86_64",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := FreeRootPort(built); err != nil || got < 6 || got > pcieRootPorts {
		t.Errorf("builder XML: port %d, %v", got, err)
	}

	all := make([]int, 0, pcieRootPorts)
	for i := 1; i <= pcieRootPorts; i++ {
		all = append(all, i)
	}
	if _, err := FreeRootPort(libvirtLike(all...)); err == nil {
		t.Error("every port taken should fail")
	}
	if _, err := FreeRootPort("<domain><devices></devices></domain>"); err == nil {
		t.Error("no root port at all should fail")
	}
}

// A device to detach names the host function only: no guest address for libvirt to compare.
func TestBuildPCIHostdevSourceXML(t *testing.T) {
	got, err := BuildPCIHostdevSourceXML("0000:01:00.1")
	if err != nil {
		t.Fatal(err)
	}
	want := `<hostdev mode="subsystem" type="pci" managed="no"><source><address domain="0x0000" bus="0x01" slot="0x00" function="0x1"></address></source></hostdev>`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	if _, err := BuildPCIHostdevSourceXML("../x"); err == nil {
		t.Fatal("a bad address is written")
	}
}
