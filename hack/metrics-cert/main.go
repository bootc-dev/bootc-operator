// SPDX-License-Identifier: Apache-2.0

package main

import (
	"flag"
	"log"

	testutil "github.com/bootc-dev/bootc-operator/test/util"
)

func main() {
	dir := flag.String("dir", "", "directory for generated certificate files")
	namespace := flag.String("namespace", "bootc-operator", "metrics Service namespace")
	flag.Parse()
	if *dir == "" {
		log.Fatal("-dir is required")
	}
	if err := testutil.GenerateMetricsCertificates(*dir, *namespace); err != nil {
		log.Fatal(err)
	}
}
