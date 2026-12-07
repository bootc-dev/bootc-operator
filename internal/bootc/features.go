// SPDX-License-Identifier: Apache-2.0

package bootc

import (
	"errors"
	"strings"
)

const (
	flagDownloadOnly   = "--download-only"
	flagFromDownloaded = "--from-downloaded"
	flagSoftReboot     = "--soft-reboot"
)

// Features lists the optional bootc capabilities the operator can use.
type Features struct {
	// DownloadOnly means `bootc switch` can stage an update locked
	// (--download-only) and apply it later (--from-downloaded).
	DownloadOnly bool
	// SoftReboot means `bootc switch --apply` accepts --soft-reboot.
	SoftReboot bool
}

// ParseFeatures detects optional features from `bootc switch --help` output.
// Probing the CLI rather than comparing versions covers distro backports.
// It fails if the output lists no options at all, so that garbage is not
// mistaken for a bootc that lacks the features.
func ParseFeatures(help []byte) (Features, error) {
	flags := helpFlags(string(help))
	if len(flags) == 0 {
		return Features{}, errors.New("no options found in bootc switch --help output")
	}
	var f Features
	f.DownloadOnly = flags[flagDownloadOnly] && flags[flagFromDownloaded]
	f.SoftReboot = flags[flagSoftReboot]
	return f, nil
}

// helpFlags returns the long flags declared in clap-style help output. Only
// lines starting with a flag are considered, so flags mentioned in the
// description of another option do not count.
func helpFlags(help string) map[string]bool {
	flags := map[string]bool{}
	for _, line := range strings.Split(help, "\n") {
		for _, field := range strings.Fields(line) {
			if !strings.HasPrefix(field, "-") {
				break
			}
			name, _, _ := strings.Cut(strings.TrimSuffix(field, ","), "=")
			if strings.HasPrefix(name, "--") {
				flags[name] = true
			}
		}
	}
	return flags
}
