# How Wire generates injectors

Start with [Generate](./wire/wire.go) to trace a `wire gen` or `wire diff` request. Both commands produce a `GenerateResult` for each matched package. Only `gen` writes the files, and it leaves files with identical bytes untouched.

## How Wire selects source

On the first run, [discovery.go](./loader/discovery.go) asks Go to select files with the `wireinject` build tag and the tags you supplied. `go list -deps -export` also gives Wire the location of each package's compiler export data. Go can use its own build cache for this step.

[LoadInjectorDeclarations](./loader/symbols.go) keeps the abstract syntax trees for packages that import Wire and for their importers. For example, if a package re-exports another package's provider set, Wire needs the original `wire.NewSet` expression. The type of that variable alone cannot identify the providers.

[The type checker](./loader/custom.go) uses one Go importer for ordinary dependencies. That keeps type identities consistent when several providers refer to the same named type. A package matched by `./...` can have no injectors. Wire keeps its place in the results with empty output.

[parse.go](./wire/parse.go) builds a `ProviderSet` from providers, interface bindings, values, fields, and injector arguments. [analyze.go](./wire/analyze.go) resolves dependencies. [wire.go](./wire/wire.go) renders the calls and cleanup functions, copies the injector file's other declarations, and formats the output.

## What happens after an edit

[output_cache.go](./wire/output_cache.go) identifies a generation request by the generator build, working directory, patterns, build settings, and output options. [discovery_cache.go](./loader/discovery_cache.go) stores the inputs, complete results, and package metadata in one file. A successful edit replaces that file. A failed generation can retain package selection, but Wire never replays partial output or saved diagnostics.

[inputs.go](./loader/inputs.go) checks local source contents, directory entries, and configuration before reusing a result. It compares the contents of module and workspace files even when the file size and timestamp stay the same. A workspace module can change dependency versions even if the injector never imports it.

| Change | Next generation |
|---|---|
| No inputs changed | Return all results without decoding the package graph or starting Go. |
| Only a dependency function body changed | Reuse the output if the dependency's declarations stayed the same. |
| A target file or another package's declaration changed | Check the edited packages and their importers against the same package selection. |
| A file joined or left a package, an import or build constraint changed, or a module changed | Ask Go to select packages again. |

Wire remembers every package edited since the last Go listing. If you rename a provider in one package and then edit a second package, the next run still uses the renamed provider. Local cgo packages bypass this cache because a C header can change a Go type.

## Diagnostics and loader modes

`wire check` can use compiler declarations for a successful check. For provider errors, Wire runs the full analysis with the same package selection. `wire show` reads a provider's source when compiler data omits its column number. It uses the provider's declared return type even if a consumer refers to that type through an alias. [fallback.go](./loader/fallback.go) delegates unsupported graphs to `go/packages`.

[mode.go](./loader/mode.go) reads `WIRE_LOADER_MODE`. The default is `auto`. Set it to `custom` to exercise the source loader or `fallback` to force `go/packages`. The source loader can still use [typed package artifacts](./loader/artifact_cache.go). [cachepaths.go](./cachepaths/cachepaths.go) resolves the directories used by the loader and `wire cache`.

To compare generation with and without saved output, run these commands in a project with an up-to-date injector package. Substitute your package path for `./wire`.

```sh
wire diff -timings ./wire
wire diff -timings ./wire
WIRE_OUTPUT_CACHE=0 wire diff -timings ./wire
```

When the second run reuses output, the trace includes `generate.output_cache=hit`. A successful declaration load reports `generate.loader=declarations`. The last command bypasses Wire's generation cache and leaves Go's build cache enabled.

## Repository checks

Run [runtests.sh](./runtests.sh) from the repository root to exercise the CI checks for your platform. [listdeps.sh](./listdeps.sh) lists dependencies for [alldeps](./alldeps). [check_api_change.sh](./check_api_change.sh) checks the public API.
