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

package main

import (
	"errors"
	"fmt"
)

func main() {
	bar, cleanup, err := injectNilCleanup()
	if err != nil || *bar != 77 {
		panic(fmt.Sprintf("injectNilCleanup: bar=%v err=%v", bar, err))
	}
	cleanup()
	fmt.Println("nil cleanup ok")

	_, cleanup, err = injectErrorCleanup()
	fmt.Println(err != nil, cleanup == nil)
}

type Foo int
type Bar int
type Baz int

func provideFoo() (*Foo, func()) {
	foo := new(Foo)
	*foo = 42
	return foo, nil
}

func provideBar(foo *Foo) (*Bar, func(), error) {
	bar := new(Bar)
	*bar = 77
	return bar, nil, nil
}

func provideBaz(foo *Foo) (Baz, func(), error) {
	return 0, nil, errors.New("bork!")
}
