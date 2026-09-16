package shell

import (
	"os"
	"runtime"
	"strconv"
)

var useGoCoreUtils bool

func init() {
	// If CRUSH_CORE_UTILS is set to either true or false, respect that.
	// Otherwise enable the Go coreutils only when the interpreter's PATH
	// offers no real GNU toolchain to pass through to: on Windows that
	// means no Git for Windows install was found, and off Windows the
	// OS's own coreutils already do the job.
	if v, err := strconv.ParseBool(os.Getenv("CRUSH_CORE_UTILS")); err == nil {
		useGoCoreUtils = v
	} else {
		useGoCoreUtils = runtime.GOOS == "windows" && !msysUtilsAvailable()
	}
}
