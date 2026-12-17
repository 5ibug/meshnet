//go:build !ios

package client

import (
	"os/exec"
	"regexp"
)

var ioPlatformUUID = regexp.MustCompile(`"IOPlatformUUID" = "([0-9A-Fa-f-]+)"`)

func osMachineID() string {
	out, err := exec.Command("/usr/sbin/ioreg", "-rd1", "-c", "IOPlatformExpertDevice").Output()
	if err != nil {
		return ""
	}
	if m := ioPlatformUUID.FindSubmatch(out); m != nil {
		return string(m[1])
	}
	return ""
}
