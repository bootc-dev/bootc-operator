// SPDX-License-Identifier: Apache-2.0

package e2eutil

import (
	"testing"

	. "github.com/onsi/gomega"
)

func TestParseLane(t *testing.T) {
	for _, tt := range []struct {
		name  string
		value string
		want  []class
		// wantErr is the rejected entry, as quoted in the error.
		wantErr string
	}{
		{"unset selects every class", "", allClasses, ""},
		{"one class", "parallel", []class{classParallel}, ""},
		{
			"list",
			"disruptive,exclusive",
			[]class{classDisruptive, classExclusive},
			"",
		},
		{
			"spaces around names",
			" disruptive , exclusive ",
			[]class{classDisruptive, classExclusive},
			"",
		},
		{"unknown class", "parallel,bogus", nil, `"bogus" is not one of`},
		{"empty entry", "parallel,", nil, `"" is not one of`},
		{"wrong case", "Parallel", nil, `"Parallel" is not one of`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			got, err := parseLane(tt.value)
			if tt.wantErr != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tt.wantErr)))
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(got).To(Equal(tt.want))
		})
	}
}
