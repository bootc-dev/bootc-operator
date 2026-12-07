// SPDX-License-Identifier: Apache-2.0

package bootc

import (
	"embed"
	"testing"

	. "github.com/onsi/gomega"
)

//go:embed testdata/switch-help-*.txt
var switchHelp embed.FS

func TestParseFeatures(t *testing.T) {
	tests := []struct {
		name    string
		data    string
		file    string
		want    Features
		wantErr string
	}{
		{
			name: "1.16.4",
			file: "testdata/switch-help-1.16.4.txt",
			want: Features{SoftReboot: true},
		},
		{
			name: "1.17.5",
			file: "testdata/switch-help-1.17.5.txt",
			want: Features{DownloadOnly: true, SoftReboot: true},
		},
		{
			name: "download only without soft reboot",
			data: "Options:\n      --apply\n      --download-only\n      --from-downloaded\n",
			want: Features{DownloadOnly: true},
		},
		{
			name: "soft reboot without download only",
			data: "Options:\n      --apply\n      --soft-reboot <X>\n",
			want: Features{SoftReboot: true},
		},
		{
			name: "download only needs both flags",
			data: "Options:\n      --apply\n      --download-only\n",
			want: Features{},
		},
		{
			name: "short flag prefix and inline value",
			data: "Options:\n  -d, --download-only\n  --from-downloaded=yes\n  --soft-reboot=<X>\n",
			want: Features{DownloadOnly: true, SoftReboot: true},
		},
		{
			name: "flag only mentioned in prose",
			data: "Options:\n      --apply\n          See --download-only and --from-downloaded\n",
			want: Features{},
		},
		{
			name: "possible values lines are not flags",
			data: "Options:\n      --apply\n          - --download-only: x\n          - --from-downloaded: y\n",
			want: Features{},
		},
		{
			name: "flag name is a substring of another flag",
			data: "Options:\n      --apply\n      --download-only-now\n      --from-downloaded-x\n      --soft-reboot-now\n",
			want: Features{},
		},
		{name: "empty", data: "", wantErr: "no options found"},
		{name: "no flags", data: "error: unrecognized subcommand\n", wantErr: "no options found"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			data := []byte(tt.data)
			if tt.file != "" {
				var err error
				data, err = switchHelp.ReadFile(tt.file)
				g.Expect(err).NotTo(HaveOccurred())
			}
			got, err := ParseFeatures(data)
			if tt.wantErr != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tt.wantErr)))
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(got).To(Equal(tt.want))
		})
	}
}
