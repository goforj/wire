# How Wire generates injectors

Start with [Generate](./wire/wire.go) to trace a `wire gen` or `wire diff` request. Both commands produce a `GenerateResult` for each matched package. Only `gen` writes the files, and it leaves files with identical bytes untouched.

## How Wire selects source

For a local pattern such as `./wire` or `./...`, [module.go](./loader/module.go) checks the active module and toolchain with `go env`. When the build matches the running toolchain, Wire follows local imports in memory. Go's `go/build` package selects files using the platform, the `wireinject` tag, and any tags you supplied.

Wire requests compiler data for imports outside the main module in one `go list -deps -export` call. Go can build missing dependencies during that call. A graph with only local packages skips it. [discovery.go](./loader/discovery.go) sends the whole request to Go for workspaces, local cgo, vendoring, and other cases where Wire cannot determine the file set safely.

[LoadInjectorDeclarations](./loader/symbols.go) uses [Go's type checker](./loader/custom.go) to check local files, including function bodies. Wire keeps syntax trees for injectors and provider sets. If a package re-exports another package's provider set, Wire needs the original `wire.NewSet` expression to identify the providers. Ordinary packages matched by `./...` keep their result slots with empty output.

[parse.go](./wire/parse.go) builds a `ProviderSet` from providers, interface bindings, values, fields, and injector arguments. [analyze.go](./wire/analyze.go) resolves dependencies. [wire.go](./wire/wire.go) renders the calls and cleanup functions, copies the injector file's other declarations, and formats the output.

## What happens after an edit

[output_cache.go](./wire/output_cache.go) identifies a generation request by the generator build, working directory, patterns, build settings, and output options. [discovery_cache.go](./loader/discovery_cache.go) stores the inputs, complete results, package metadata, and checked local declarations in one file. A successful edit replaces that file. A failed generation can retain package selection, but Wire never replays partial output or saved diagnostics.

[inputs.go](./loader/inputs.go) checks local source contents, directory entries, and configuration before reusing a result. It compares the contents of module and workspace files even when the file size and timestamp stay the same. A workspace module can change dependency versions even if the injector never imports it.

| Change | Next generation |
|---|---|
| No inputs changed | Return all results without decoding the package graph or starting Go. |
| Only a dependency function body changed | Reuse the output if the dependency's declarations stayed the same. |
| A target file or another package's declaration changed | Check the edited packages and their importers against the same package selection. |
| A file joined or left a package, an import or build constraint changed, or a module changed | Select files again and resolve the new imports. |

Wire tracks edits since the last package selection. A change invalidates the saved types for that package and every package that imports it, directly or indirectly. Unrelated packages can still reuse their checked types. If you rename a provider in one package and then edit a second package, the next run still uses the renamed provider. Local cgo packages bypass this cache because a C header can change a Go type.

## Diagnostics and loader modes

`wire check` can use compiler declarations for a successful check. For provider errors, Wire runs the full analysis with the same package selection. `wire show` reads a provider's source when compiler data omits its column number. It uses the provider's declared return type even if a consumer refers to that type through an alias. [fallback.go](./loader/fallback.go) delegates unsupported graphs to `go/packages`.

[mode.go](./loader/mode.go) reads `WIRE_LOADER_MODE`. The default is `auto`. Set it to `custom` to exercise the source loader or `fallback` to force `go/packages`. The source loader can still use [typed package artifacts](./loader/artifact_cache.go). [cachepaths.go](./cachepaths/cachepaths.go) resolves the directories used by the loader and `wire cache`.

To compare generation with and without saved output, run these commands in a project with an up-to-date injector package. Substitute your package path for `./wire`.

```sh
wire diff -timings ./wire
wire diff -timings ./wire
WIRE_OUTPUT_CACHE=0 wire diff -timings ./wire
```

The trace shows how Wire handled the request.

| Trace entry | Meaning |
|---|---|
| `loader.discovery.module.packages` | Number of local packages Wire selected directly. |
| `loader.discovery.external.imports` | Number of distinct imports Wire sent to Go. |
| `loader.discovery.full` | Reason Wire delegated package selection to Go. |
| `loader.declarations.reused` | Number of unchanged packages whose saved types remain valid. |
| `generate.loader=declarations` | Wire generated the injector from checked declarations. |
| `generate.output_cache=hit` | Wire returned previously generated bytes. |

The last command bypasses Wire's generation cache and leaves Go's build cache enabled.

## Repository checks

Run [runtests.sh](./runtests.sh) from the repository root to exercise the CI checks for your platform. [listdeps.sh](./listdeps.sh) lists dependencies for [alldeps](./alldeps). [check_api_change.sh](./check_api_change.sh) checks the public API.
