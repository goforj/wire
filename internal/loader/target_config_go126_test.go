// Copyright 2026 The Wire Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build go1.26

package loader

import (
	"strings"
	"testing"
)

func TestLoadPackagesCustomHonorsModuleGoVersionGo126(t *testing.T) {
	source := strings.Join([]string{
		"package versioned",
		"",
		"func New() *int { return new(1 + 2) }",
		"",
	}, "\n")
	for _, test := range []struct {
		name       string
		goVersion  string
		wantErrMsg string
	}{
		{name: "old language version", goVersion: "1.25.0", wantErrMsg: "requires go1.26 or later"},
		{name: "new language version", goVersion: "1.26.0"},
	} {
		t.Run(test.name, func(t *testing.T) {
			runModuleGoVersionCase(t, source, test.goVersion, test.wantErrMsg)
		})
	}
}
