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

//go:build wireinject

package main

import "github.com/goforj/wire"

type Box[T any] struct{ Value T }

type Pair[A, B any] struct {
	First  A
	Second B
}

func Identity[T any](v T) T { return v }

var DefaultPair = Pair[int, string]{First: 1, Second: "two"}

type Result struct {
	Box  Box[int]
	Pair Pair[int, string]
}

func inject() Result {
	wire.Build(provideBox, wire.Value(Pair[int, string]{First: 3, Second: "three"}), provideResult)
	return Result{}
}
