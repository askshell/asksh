//go:build darwin

package updater

import (
	"os/exec"
	"strings"
)

func isRosettaTranslated() bool {
	out, err := exec.Command("sysctl", "-n", "sysctl.proc_translated").Output()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) == "1"
}
