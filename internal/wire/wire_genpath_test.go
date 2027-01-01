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

package wire

import (
	"runtime/debug"
	"testing"

	"golang.org/x/tools/go/packages"
)

// TestDefaultGenerateCommand protects a Google Wire application's module graph
// and keeps the native GoForj workflow under the project's version control.
func TestDefaultGenerateCommand(t *testing.T) {
	const module = "github.com/goforj/wire"
	const command = module + "/cmd/wire"
	const native = "go run -mod=mod " + command
	const google = "github.com/google/wire"
	const version = "v1.5.1-0.20270101025951-9b16204af202"
	installed := debug.BuildInfo{Path: command, Main: debug.Module{Path: module, Version: version, Sum: "h1:fixture"}}
	for _, test := range []struct {
		name   string
		marker string
		change func(*debug.BuildInfo)
		want   string
	}{
		{"google", google, nil, native + "@" + version},
		{"release", google, func(b *debug.BuildInfo) { b.Main.Version = "v1.5.0" }, native + "@v1.5.0"},
		{"local checkout", google, func(b *debug.BuildInfo) { b.Main.Sum = "" }, "wire"},
		{"development", google, func(b *debug.BuildInfo) { b.Main.Version = "(devel)" }, "wire"},
		{"replaced module", google, func(b *debug.BuildInfo) { b.Main.Replace = &debug.Module{Path: "../wire"} }, "wire"},
		{"custom binary", google, func(b *debug.BuildInfo) { b.Path = "example.org/mytool" }, "wire"},
		{"different module", google, func(b *debug.BuildInfo) { b.Main.Path = "example.org/wire" }, "wire"},
		{"native", module, nil, native},
		{"other import", "example.org/wire", nil, native},
	} {
		t.Run(test.name, func(t *testing.T) {
			info := installed
			if test.change != nil {
				test.change(&info)
			}
			pkg := &packages.Package{Imports: map[string]*packages.Package{test.marker: {}}}
			if got := defaultGenerateCommand(pkg, &info); got != test.want {
				t.Fatalf("got %q, want %q", got, test.want)
			}
		})
	}
	pkg := &packages.Package{Imports: map[string]*packages.Package{google: {}}}
	if got := defaultGenerateCommand(pkg, nil); got != "wire" {
		t.Errorf("without build information got %q, want wire", got)
	}
}
