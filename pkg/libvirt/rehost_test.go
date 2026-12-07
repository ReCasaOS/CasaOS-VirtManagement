package libvirt

import (
	"strings"
	"testing"
)

const storedDomain = `<domain type='kvm'>
  <name>1a2b</name>
  <os firmware='efi'>
    <type arch='x86_64' machine='pc-q35-9.2'>hvm</type>
    <loader readonly='yes' type='pflash' format='raw'>/usr/share/OVMF/OVMF_CODE_4M.fd</loader>
    <nvram template='/usr/share/OVMF/OVMF_VARS_4M.fd' templateFormat='raw' format='raw'>/var/lib/libvirt/qemu/nvram/1a2b_VARS.fd</nvram>
  </os>
  <devices>
    <filesystem type='mount' accessmode='passthrough'>
      <driver type='virtiofs'/>
      <binary path='/usr/libexec/virtiofsd'/>
      <source dir='/DATA/Media'/>
      <target dir='media'/>
    </filesystem>
    <filesystem type='mount'>
      <driver type='virtiofs'/>
      <binary path="/usr/libexec/virtiofsd" xattr='on'/>
      <source dir='/DATA/Docs'/>
      <target dir='docs'/>
    </filesystem>
    <emulator-like><binary path='/opt/other/tool'/></emulator-like>
  </devices>
</domain>`

func TestRehostPointsSharesAtThisHostsVirtiofsd(t *testing.T) {
	got := Rehost(storedDomain, "/usr/lib/qemu/virtiofsd")

	want := strings.ReplaceAll(storedDomain, "/usr/libexec/virtiofsd", "/usr/lib/qemu/virtiofsd")
	if got != want {
		t.Fatalf("got:\n%s", got)
	}
	if !strings.Contains(got, "/opt/other/tool") {
		t.Error("a binary that is not virtiofsd was rewritten")
	}
}

func TestRehostLeavesTheDefinitionWithoutAVirtiofsdHere(t *testing.T) {
	if got := Rehost(storedDomain, ""); got != storedDomain {
		t.Fatalf("got:\n%s", got)
	}
}

func TestResolvedFirmwareIsTakenOut(t *testing.T) {
	got, changed := WithoutResolvedFirmware(storedDomain)
	if !changed {
		t.Fatal("nothing taken out")
	}
	for _, gone := range []string{"OVMF_CODE_4M.fd", "OVMF_VARS_4M.fd", "templateFormat"} {
		if strings.Contains(got, gone) {
			t.Errorf("%s is still there:\n%s", gone, got)
		}
	}
	for _, kept := range []string{"<loader readonly='yes' type='pflash' format='raw'></loader>", "<nvram format='raw'>/var/lib/libvirt/qemu/nvram/1a2b_VARS.fd</nvram>", "/usr/libexec/virtiofsd", "machine='pc-q35-9.2'"} {
		if !strings.Contains(got, kept) {
			t.Errorf("%s is gone:\n%s", kept, got)
		}
	}
}

func TestNothingToTakeOutSaysSo(t *testing.T) {
	plain := `<domain><os firmware='efi'><loader type='pflash'/></os></domain>`
	if got, changed := WithoutResolvedFirmware(plain); changed || got != plain {
		t.Fatalf("changed=%v got %s", changed, got)
	}
}
