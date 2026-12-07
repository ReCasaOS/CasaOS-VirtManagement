package libvirt

import "regexp"

// A definition taken on one machine and defined on another names files of the
// first. These two keep the document byte for byte apart from what they
// replace, as WithShares does: re-encoding would lose what is not modelled.

var virtiofsdBinary = regexp.MustCompile(`(<binary\b[^>]*?\bpath=)(['"])[^'"]*/virtiofsd(['"])`)

// Rehost returns a domain's XML with its virtiofs shares served by virtiofsd,
// the binary of this host: Debian and Ubuntu do not install it at the same
// place. With no virtiofsd here the definition is left as it is.
func Rehost(domainXML, virtiofsd string) string {
	if virtiofsd == "" {
		return domainXML
	}

	return virtiofsdBinary.ReplaceAllString(domainXML, "${1}${2}"+virtiofsd+"${3}")
}

var (
	loaderPath    = regexp.MustCompile(`(<loader\b[^>]*>)[^<]+(</loader>)`)
	nvramTag      = regexp.MustCompile(`<nvram\b[^>]*>`)
	nvramTemplate = regexp.MustCompile(`\s+template(Format)?=(?:'[^']*'|"[^"]*")`)
)

// WithoutResolvedFirmware returns a domain's XML without the firmware files
// libvirt picked on the machine it was defined on (the loader's path, the
// template of the UEFI variables), so that libvirt picks them again here, and
// whether it took anything out. Where the variables are kept stays.
func WithoutResolvedFirmware(domainXML string) (string, bool) {
	out := loaderPath.ReplaceAllString(domainXML, "${1}${2}")
	out = nvramTag.ReplaceAllStringFunc(out, func(tag string) string { return nvramTemplate.ReplaceAllString(tag, "") })

	return out, out != domainXML
}
