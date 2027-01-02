# How Wire generates injectors

Start with [Generate](./wire/wire.go) to trace a `wire gen` or `wire diff` request. Both commands produce a `GenerateResult` for each matched package. Only `gen` writes the files, and it leaves files with identical bytes untouched.

## How Wire selects source

For a local pattern such as `./wire` or `./...`, [module.go](./loader/module.go) checks the active module and toolchain with `go env`. When the build matches the running toolchain, Wire follows local imports in memory. Go's `go/build` package selects files using the platform, the `wireinject` tag, and any tags you supplied.

Use a comma list such as `-tags=sqlite,debug` to pass the same tags to `wire gen` and `go build`. Wire also accepts its original quoted and whitespace-separated lists. Adding `wireinject` to those lists can make Go interpret literal quotes or tabs differently than it would without the prefix.

For a single module with its dependencies already downloaded, [dependencies.go](./loader/dependencies.go) can select standard library and dependency sources directly. Wire checks the selected versions and the module cache's checksum records against `go.mod` and `go.sum`. If a download is missing or a version is ambiguous, Go resolves the imports.

A short module name such as `backend` can use the same path. If the name could overlap with the standard library, Wire lets Go resolve it. For example, in a module named `net`, a local `http` package could conflict with `net/http`.

Workspaces, replacements, vendoring, and older module graphs can require `go list -deps`. Wire asks Go which files and imports belong to the build. The default loader never requests `-export`.

Wire reads source files from disk. If `GOFLAGS` specifies an `-overlay`, Go can see a different provider in the replacement file. Wire stops before writing an injector. Save the replacements to disk and remove `-overlay` from `GOFLAGS` before running Wire.

Before caching a selection, Wire checks that the current files still match it. It reuses the build settings from the local scan. When Go selected the files, Wire asks that toolchain for the active build tags. This prevents an edit to a constraint such as `//go:build go1.27` from saving the wrong provider after you upgrade Go.

When every pattern contains `...`, `wire gen` and `wire diff` skip directories containing only `_test.go` files. For example, `wire gen ./...` can generate an injector in `service` even if `integration` contains only tests. Both `wire gen ./integration` and `wire gen ./... ./integration` still report that Wire cannot determine the output directory.

Generate packages that supply types or values before running Wire. For example, Wire needs the value of `schema.Size` to match a provider that returns `[schema.Size]byte`.

A dependency can register generated assets with a blank import such as `import _ "example.com/app/assets"`. You can run `wire gen ./wire` or `wire diff ./wire` first if only dependencies in the same main module import the missing package and every import uses `_`. Generate the assets before running `wire check`, `wire show` or `go build`. Wire also reports the missing package if you include the importer in the generation targets, for example with `wire gen ./...`.

For a cross-build, Wire checks the target against the active toolchain's list of platforms. It runs `go tool dist list -broken` because Go recognizes the platform name even when a port has known build failures. A native build skips this query.

For example, suppose your module `example.org/app` requires the submodule `example.org/app/db`. If the app also has a local `db` package, both modules could supply the same import. Wire asks Go to resolve it. If Go reports an ambiguous import, generation fails and leaves the previous injector in place.

Go's directory index can reuse old build constraints if a checkout preserves file sizes and timestamps. When Go selects the project's files, Wire sets `GODEBUG=goindex=0` for that child process. Reading constraints again can slow selection. The setting leaves your shell and other Go commands unchanged.

After selecting local files itself, Wire can use Go's index to resolve exact dependency paths. It treats installed Go toolchains and downloaded modules as read-only. For each local replacement, Wire independently checks the package name, files and imports against the source on disk. If they disagree, Wire asks Go to select the entire graph with indexing disabled.

## How Wire checks types

[source.go](./loader/source.go) schedules each required package once and shares its types across importers. For example, if an injector imports `time` and a provider returns an alias of `time.Time`, both references must resolve to the same type.

[outline.go](./loader/outline.go) parses dependency source and keeps exported declarations, their methods, and the private declarations they need. Wire can skip type-checking an import used only in a dependency function body. [Go's type checker](./loader/custom.go) checks local packages, including function bodies. Wire keeps the syntax trees for injectors and provider sets so it can read expressions such as `wire.NewSet`.

Wire checks declarations against each module's Go version and honors release tags on individual files. It reports import errors such as an inaccessible `internal` package and stops before matching providers if it cannot resolve their types. For example, a checker that cannot evaluate two array lengths could mistake a three-byte input for a four-byte input.

An error confined to an imported function body can still leave its signature usable. Run `go test ./...` to check the implementation too.

Wire uses the Go parser and type checker it was built with. After you upgrade Go, a dependency or even the standard library can use syntax that an older Wire binary cannot read. Wire keeps the original diagnostic and shows both Go versions. If you installed Wire with `go install ...@version`, it also prints a command to rebuild that version with the project's Go toolchain. For a local fork or a module replacement, rebuild from the same source.

If your project already declares Wire as a [Go tool](https://go.dev/ref/mod#go-mod-file-tool), run `go tool wire diff .` from the injector directory. Go builds the project's chosen version of Wire with its active toolchain.

An imported package can define a provider set or re-export one from another module. For a variable such as `var New = service.New`, the type alone cannot tell Wire which constructor to call. Wire reads the initializer and follows it back to the original function or provider set.

For an imported function such as `func Read() int`, Wire can use the signature even if the body calls C. If the API itself uses a C type, or a package needs SWIG bindings, Wire asks `go list -compiled` for the generated Go files. Local cgo packages also need this step because Wire checks their function bodies. This can run native build tools. Wire checks the generated files with the same type checker and writes `wire_gen.go` next to the original injector.

[parse.go](./wire/parse.go) builds a `ProviderSet` from providers, interface bindings, values, fields, and injector arguments. [analyze.go](./wire/analyze.go) resolves dependencies. [wire.go](./wire/wire.go) renders the calls and cleanup functions, copies the injector file's other declarations, and formats the output.

The imported Wire package determines what `wire.Bind(new(I), new(T))` means.

- With Google Wire v0.2.0, Wire prefers `*T` when both `T` and `*T` implement `I` and both providers exist. If only a `T` provider exists and `T` implements `I`, Wire can still use it.
- With modern Google Wire and GoForj Wire, the same call requests `T`. Use `new(*T)` to request `*T`.

## What happens after an edit

[output_cache.go](./wire/output_cache.go) identifies a generation request by the generator build, Go executable, working directory, patterns, build settings, and output options. [discovery_cache.go](./loader/discovery_cache.go) stores one file per request.

[request_file.go](./loader/request_file.go) puts the package graph first and a small index at the end of the file. The index holds the input fingerprints, generated results, and a checksum of the graph. Wire verifies the index and checks the inputs first. On a hit, it can return the result without reading the graph. If it needs the saved declarations, it verifies the graph against the checksum before decoding it.

For a release build, Wire uses its module version as the generator identity. If the build contains a module replacement or local edits, Wire fingerprints the executable so two builds with the same reported version cannot share generated output.

On a cache hit, Wire checks local files without holding all their contents in memory. If generation needs to read a file again, Wire checks its contents against the earlier fingerprint. A change between reads prevents Wire from caching that result.

Wire uses the same target for file selection and type checking. For example, `GOARCH=386` can change which files Go selects in a dependency and the value of `unsafe.Sizeof(uintptr(0))`. Wire records the architecture with the request. When no saved target is available, it asks Go for the target architecture. A version manager can select a different target from the one running Wire.

If you save a file during generation, run Wire again after the save. The first run can still reflect the earlier version. Wire retries package selection once if it detects a change during discovery. If the inputs keep changing, it skips the cache write.

Wire only caches complete generated output. If the first run finds an error in the injector, Wire can still save its checked imports. The next run checks the injector again, so you see the current error or the repaired output. A failed run cannot replace a successful result with those imports.

A targeted run can still generate an injector when a dependency has a valid signature and a type error inside a function body. An unchanged repeat can reuse that output. Wire keeps the file selection and checked external declarations, discards the local types, and checks the local packages again after an edit. Run `wire check ./...` to check the provider package itself.

[inputs.go](./loader/inputs.go) checks local source contents, directory entries, and configuration before reusing a result. It compares the contents of module and workspace files even when the file size and timestamp stay the same. A workspace module can change dependency versions even if the injector never imports it.

Adding a `vendor` directory can change which packages Go selects before `vendor/modules.txt` exists. Wire also checks for new directories that could supply the same import through a workspace member or a local replacement. When two such directories exist, Wire skips the request cache. In GOPATH mode, each importer can have its own vendor search path, so Wire asks Go to select packages on every run.

| Change | Next generation |
|---|---|
| No inputs changed | Return the saved results without decoding the package graph. |
| Only a local dependency function body changed | Reuse the output if the dependency's declarations stayed the same. |
| A target file or another package's declaration changed | Check the edited packages and their importers against the same package selection. |
| A file added an import already used by a sibling file | Verify the package's imports and check the edited code using the existing graph. |
| A file joined or left a package, a package gained or lost an import, a build constraint or module changed, or a package symlink points elsewhere | Select files again and resolve the new imports. |

Suppose you edit the body of an imported provider and run Wire. Wire can reuse the output and record the edit in the index without decoding the package graph. If you then rename the injector, Wire checks the edited package again. When the check succeeds and the declarations still match, Wire can reuse the types of packages that import it.

A signature change also affects the packages that import the provider, directly or indirectly. Wire checks those packages again. If the edited package fails its check or changes again while Wire reads it, Wire rechecks the local import chain.

With a direct Go installation or a link to a standard SDK, an unchanged request can skip starting Go. Wire checks the executable's path, link destination, size, and modification time. It also checks the `pkg/tool` directories Go uses to locate the SDK. Adding or removing one can switch SDKs without changing the executable.

When you enter the same checkout through two directory links, Go can find a different `go.work` above each one. Wire keeps those workspace selections separate and watches for a new `go.work` along the path Go searches.

Wire tracks the SDK's `go.env` and the installation that `GOROOT` points to. Changing either one can select a different provider. If you set `GOROOT=../go`, Wire resolves it from the physical project directory, even when you entered through a symlink.

On a fresh scan, Wire uses one `go env` response for the module, toolchain, build flags, and target. Before saving the selection, Wire checks that the executable, SDK layout, and effective settings still match. It also checks that the standard library came from that SDK. When a launcher runs `go list`, Wire verifies the dependency files against the selected target before caching them. For example, a Linux build of `syscall` exposes different constants than a macOS build.

A version manager can change the Go version or set `GOFLAGS=-race` without changing the launcher on `PATH`. For a launcher or an unfamiliar SDK layout, Wire asks Go for its effective settings before each reuse. Wire compares a digest of the response so the cache can detect a change without storing the raw flags.

## When a provider uses C

A C header can change a provider's return type from `[3]byte` to `[4]byte` without changing any Go source. When Wire needs native declarations, it asks Go for the generated bindings and replaces the original package selection. If another native package appears during that step, Wire retries before saving the result.

On a repeat, [native.go](./loader/native.go) checks the package sources, headers, generated Go files and C compiler. A compiler dry run reports the active version without compiling the application. If a header changes or the Go build cache loses a binding, Wire asks Go for the bindings again.

Wire skips this cache for SWIG, C++ and Fortran files, native packages with `pkg-config` or embedded files, and compiler setups it cannot verify. Go tracks headers in the package directory. If you change a system header or a library outside that directory, clear the Go build cache with `go clean -cache` before regenerating.

## Diagnostics and loader modes

Wire reports Go errors in the packages you request. For example, `wire gen ./app` can use an imported provider's valid signature while you finish writing its body. If you want to check the provider package too, run `wire check ./...` from the module root.

`gen`, `diff`, `check`, and `show` use the same source loader. For example, if you type `db.NewPol` instead of `db.NewPool`, the exported declarations are enough to report the typo. For `db.newPool`, Wire may need to read the package again to distinguish an unexported function from a missing one.

`wire check` and `wire show` share checked declarations in the discovery cache. If the saved declaration for `time.Now` has a line number but no column, `show` reads that file and looks up the function by name. Wire can recheck the source when the declaration doesn't match or a diagnostic needs more detail. `show` uses the provider's declared return type even if a consumer refers to it through an alias.

[mode.go](./loader/mode.go) reads `WIRE_LOADER_MODE`. The default, `auto`, returns errors from the source loader directly. To compare with the older loaders, set `custom` for Wire's full source loader or `fallback` for `go/packages`. Only these explicit modes can use the [package driver](./loader/fallback.go). The custom mode can also reuse [typed package artifacts](./loader/artifact_cache.go).

## Compare the loaders on your project

Start in an injector package with a known good `wire_gen.go`. Use the same tags, header, and generation command you used to create it. These commands compare the file on disk with normal generation, a run without the output cache, and a run through `go/packages`.

```sh
wire diff .
WIRE_OUTPUT_CACHE=0 wire diff .
WIRE_LOADER_MODE=fallback wire diff .
```

Each command should exit with status 0 and print no diff. A difference leaves the file untouched and prints the lines that would change. If all three agree, you have checked the generated bytes for this package. Run the project's tests to verify what the injector constructs at runtime.

To compare generation with and without saved output, run these commands in a project with an up-to-date injector package. Substitute your package path for `./wire`.

```sh
wire diff -timings ./wire
wire diff -timings ./wire
WIRE_OUTPUT_CACHE=0 wire diff -timings ./wire
```

The first command reports how Wire selected the files unless the result was already cached. Look for `generate.output_cache=hit` on the second run. The last command bypasses Wire's generation cache and leaves Go's build cache enabled.

| Trace entry | Meaning |
|---|---|
| `loader.discovery.sdk.wall` | Time spent resolving the module and effective Go settings. |
| `loader.discovery.launcher.wall` | Time spent checking the effective settings through a launcher or an unfamiliar SDK layout. |
| `loader.discovery.module.packages` | Number of local packages Wire selected directly. |
| `loader.discovery.external.imports` | Number of distinct imports outside the main module. |
| `loader.discovery.external.wall` | Time Wire spent selecting dependency sources directly. |
| `loader.discovery.metadata` | Reason Wire asked Go to resolve external imports. |
| `loader.discovery.full` | Reason Wire delegated package selection to Go. |
| `loader.declarations.source.wall` | Time spent checking the selected source graph. |
| `loader.declarations.external.checked` | Number of external packages Wire type-checked. |
| `loader.declarations.encode.cumulative` | Total time workers spent encoding declarations for later edits. |
| `loader.declarations.reused` | Number of unchanged packages whose saved types remain valid. |
| `load.packages.backend=declarations` | Wire loaded the requested packages from source or saved declarations. |
| `generate.loader=declarations` | Wire generated the injector from checked declarations. |
| `generate.diagnostics=declarations` | Wire reported an error directly from checked declarations. |
| `generate.output_cache=hit` | Wire returned previously generated bytes. |

## Repository checks

To check that ordinary Wire commands leave Go's build cache empty, run the [dependency source tests](./wire/source_generation_test.go) from the repository root.

```sh
go test ./internal/wire -run '^Test(GenerateFromDependencySource|CheckAndShowFromSource)$' -count=1
```

The tests supply two modules through a local file proxy, disable downloads, and switch to an empty Go build cache. They check provider edits, private names, error locations, and generation with the cache disabled. Undoing a broken edit must restore the last successful cache hit.

Run [runtests.sh](./runtests.sh) from the repository root to exercise the CI checks for your platform. [listdeps.sh](./listdeps.sh) lists dependencies for [alldeps](./alldeps). [check_api_change.sh](./check_api_change.sh) checks the public API.
