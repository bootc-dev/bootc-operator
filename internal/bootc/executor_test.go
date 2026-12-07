// SPDX-License-Identifier: Apache-2.0

package bootc

import (
	"testing"

	. "github.com/onsi/gomega"
)

func TestBootcApplyUpdateArgs(t *testing.T) {
	tests := []struct {
		name       string
		softReboot bool
		want       []string
	}{
		{
			name: "full reboot",
			want: []string{"bootc", "switch", "--from-downloaded", "--apply"},
		},
		{
			name:       "soft reboot",
			softReboot: true,
			want: []string{
				"bootc", "switch", "--from-downloaded", "--apply", "--soft-reboot=auto",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(bootcApplyUpdateArgs(tt.softReboot)).To(Equal(tt.want))
		})
	}
}
