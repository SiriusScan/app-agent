package reporting

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"runtime"
	"strconv"
	"strings"
)

// scanRootEnv moves the folder that some templates' commands search.
const scanRootEnv = "SIRIUS_TEMPLATE_SCAN_ROOT"

// CheckContext says who looks, and from where. It returns "" if that is unknown.
// Machine ID and home folder are only sent as part of a hash.
func CheckContext(hostID string) string {
	uid := strconv.Itoa(os.Geteuid())
	if uid == "-1" { // Windows
		current, err := user.Current()
		if err != nil {
			return ""
		}
		uid = current.Uid
	}
	if hostID == "" {
		return ""
	}
	machine, err := machineID()
	if err != nil {
		return ""
	}

	env := strings.Join([]string{"sirius-agent-env-v1", machine, os.Getenv("HOME"), os.Getenv(scanRootEnv)}, "\x00")
	hash := sha256.Sum256([]byte(env))
	return fmt.Sprintf("agent:%s;uid:%s;env:%x", hostID, uid, hash[:8])
}

// machineID is empty outside Linux, where reading it needs a shell or another
// dependency. Two such machines with the same host ID, user, HOME and scan root
// have the same context.
func machineID() (string, error) {
	if runtime.GOOS != "linux" {
		return "", nil
	}
	return readMachineID("/etc/machine-id")
}

// readMachineID returns "" if there is no file, as in a minimal container. An ID
// that exists but cannot be read is an error: it must not look like none.
func readMachineID(path string) (string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}
