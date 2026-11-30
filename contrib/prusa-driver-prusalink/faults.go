// The codes this driver fails with. A caller branches on the code with
// fault.HasCode, which survives wrapping, so no sentinel is declared anywhere
// else in this module.
package prusalink

import (
	"fmt"
	"net/http"

	"github.com/prusa3d/prusa-connect/sdk/fault"
)

// faultDomain is this module's namespace, derived from its Go module path
// web-sache.de/prusa-driver-prusalink. No other author can register a code
// under it.
//
//nolint:gochecknoglobals // a domain built once at start-up; a const cannot hold one.
var faultDomain = mustDomain("de.web-sache.aux.prusa-driver-prusalink")

//nolint:gochecknoglobals // definitions built once at start-up.
var (
	// InvalidConfig is a `config` block this driver cannot act on. The
	// operator has to change the configuration file, so no retry can help.
	InvalidConfig = fault.Register(faultDomain, "INVALID_CONFIG", http.StatusBadRequest, fault.Document(
		"The configuration for this PrusaLink connector cannot be read",
		"Correct the connector's config block and reload. The message names the key.",
		fault.RetryNever,
		fault.ShowDetail,
		"key",
	))

	// DeviceUnreachable is a PrusaLink printer that did not answer, answered
	// with the wrong API key, or answered something this driver cannot read.
	// A printer that is switched off, booting or on a wrong address answers
	// the next attempt once that is fixed, so a retry is allowed.
	DeviceUnreachable = fault.Register(faultDomain, "DEVICE_UNREACHABLE", http.StatusBadGateway, fault.Document(
		"The PrusaLink printer did not answer",
		"Check that the printer is switched on, that the address in the connector endpoint reaches it, "+
			"and that the X-Api-Key it was given is still the one shown in PrusaLink's own settings.",
		fault.RetryAllowed,
		fault.ShowDetail,
		"address",
	))
)

// mustDomain builds this driver's fault domain. A name the sdk refuses is a
// mistake in this file, so it stops the process at start-up rather than
// reporting a failure with an empty code.
func mustDomain(name string) fault.Domain {
	domain, err := fault.NewDomain(name)
	if err != nil {
		panic(fmt.Sprintf("prusalink: %s is not a fault domain: %v", name, err))
	}

	return domain
}
