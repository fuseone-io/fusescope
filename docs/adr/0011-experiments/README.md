# Native symbolication P1: owned fixtures and bounded measurements

Experiment for accepted [ADR 0011](../0011-native-symbolication.md), tracked by
[#442](https://github.com/fuseone-io/fusescope/issues/442) under shared plan
[#191](https://github.com/fuseone-io/fusescope/issues/191) and Android level 2
[#441](https://github.com/fuseone-io/fusescope/issues/441).

This is an isolated command and fixture generator. It adds no backend endpoint,
artifact storage/schema, collector pipeline or production symbolication. It
does not load or execute the fixture binaries. No dependency was added; parsing
uses Go's `debug/elf`, `debug/macho` and `debug/dwarf`, plus existing error/test
helpers. Fixture sources are ours, not copied from a vendor SDK.

## Reproduce on Linux/amd64

Requirements: Go 1.26.10, GCC/binutils, Bash, Python 3, GNU time, timeout and
prlimit. macOS is not required to cross-build the thin Mach-O fixture.

From the repository root:

```sh
GOTOOLCHAIN=go1.26.10 go test -race ./docs/adr/0011-experiments -count=1
GOTOOLCHAIN=go1.26.10 go vet ./docs/adr/0011-experiments
bash docs/adr/0011-experiments/generate.sh /tmp/native-symbol-p1
bash docs/adr/0011-experiments/measure.sh /tmp/native-symbol-p1 > /tmp/native-symbol-p1/results.json
```

The generator prints the ELF `native_leaf` and Mach-O `main.probe` addresses.
The ELF uses `-Ttext-segment=0x200000` so its virtual address differs from its
file offset. Tests obtain the function's address independently from the symbol
table and prove that Android `rel_pc` remains unchanged, while a profiling file
offset is converted through its `PT_LOAD` segment. Mach-O tests add a nonzero
runtime slide, then remove it to recover the preferred address.

The CLI accepts an address kind, expected architecture and optional expected
GNU build ID/UUID. It builds a simple range index and resolves one address;
lookup is linear and this index is not a production cache implementation.
Missing DWARF and wrong identities/architectures are rejected. Missing lookup
results retain empty function/file/line fields rather than inventing a match.

Compiler versions, source paths and build flags can change build IDs and UUIDs.
Tests discover identities from the contents rather than hardcoding them. The
recorded results include SHA-256 for the exact measured artifacts; regenerating
with a different toolchain or checkout path need not produce the same hashes.

The ELF32 regression fixture is compiled with `gcc -m32 -c` and linked with
`ld -m elf_i386 -shared`, without a 32-bit libc dependency. It verifies relative
PCs, file-offset mapping, build IDs and zlib DWARF lookup, plus decoded-size and
truncated-header rejection. This is x86 evidence, not Android ARM/NDK evidence;
the initial measurement table below predates this extension.

## Initial measurements, recorded 2026-11-20

Linux x86_64, Go 1.26.10, GCC 13.3.0, binutils 2.42. Five independent processes
per artifact; median inspection time and total allocated bytes, maximum Linux
process RSS. Inspection includes preflight, DWARF extraction, range-index
construction, one lookup, JSON sizing of the index and memory-stat collection.
It excludes reading the input file and process startup. RSS includes the input,
Go runtime and parser. These are local warm-file measurements, not SLOs.

| Fixture | File bytes | JSON index bytes | Median inspect ms | Allocated MiB | Peak RSS MiB |
|---|---:|---:|---:|---:|---:|
| ELF, DWARF 4 | 16,160 | 309 | 0.421 | 0.03 | 3.98 |
| Separate ELF debug file | 4,608 | 309 | 0.487 | 0.03 | 3.98 |
| ELF zlib sections | 16,096 | 309 | 0.434 | 0.11 | 4.23 |
| ELF, DWARF 5 | 16,256 | 309 | 0.423 | 0.03 | 3.98 |
| Synthetic ELF, 10,001 functions | 2,527,128 | 3,288,057 | 31.834 | 35.97 | 22.47 |
| Thin Mach-O ARM64, Go DWARF | 2,385,522 | 3,560,779 | 34.603 | 31.82 | 25.63 |
| ELF with debug stripped | 15,000 | rejected | — | — | 3.98 |

Raw data and exact identities: [results.json](results.json). The Mach-O fixture
resolves `main.probe` to `main.go:4`, with a UUID; the C fixture resolves
`native_leaf` to `native.c`. Separate-debug and compressed variants preserve the
original ELF identity and function lookup. The large ELF has 40,003 line ranges;
the Mach-O file has 2,283 function ranges and 49,702 line ranges, including its Go
runtime. The 10,000 extra C functions are generated from the owned template.

The serialized index exceeds the two larger input files by about 1.3–1.5x, and
parsing allocates roughly 32–36 MiB for these 2.3–2.4 MiB inputs. Raw upload size
alone therefore cannot define native quota or concurrent parsing admission.
Decoded data, derived indexes and per-worker memory/time must also count. JSON
is only a sizing baseline here; a production index format has not been chosen.

## Experimental limits and rejection coverage

The command defaults to 32 MiB raw input, 64 MiB aggregate declared decoded
sections, 4,096 headers and 200,000 DWARF entries/function ranges/line ranges.
The file and decoded limits are configurable within experimental ceilings.
These values bound the experiment; no production acceptance limit is selected
from this small sample.

Preflight rejects truncated/overflowing file ranges, excessive header counts,
section and relocation ranges (including zero-fill budget bypasses), Mach-O symbol-table counts, ELF zlib expansion
claims and unsupported formats before calling the relevant standard parser.
Panics are converted to rejected inspections. These checks do not make Go's
debug libraries a hardened in-process parser for hostile inputs.

Each measurement is run with a 10-second wall timeout, 5 CPU seconds, a 4 GiB
virtual-address-space ceiling and `GOMEMLIMIT=256MiB`. The latter is a soft Go GC
target, not an independent heap cap; RLIMIT_AS caps virtual address space, not
RSS. Resource enforcement is applied to the parser process, not a goroutine.
The measured RSS is separate from these runner ceilings.

Fuzz reproduction, from the repository root:

```sh
GOTOOLCHAIN=go1.26.10 go test -c -fuzz=FuzzPreflight -o /tmp/native-symbol-fuzz ./docs/adr/0011-experiments
cd docs/adr/0011-experiments
GOMEMLIMIT=256MiB GOMAXPROCS=2 timeout -s KILL 30s prlimit --as=8589934592 --cpu=20 -- \
  /tmp/native-symbol-fuzz -test.run='^$' -test.fuzz=FuzzPreflight \
  -test.fuzztime=10s -test.parallel=2 -test.fuzzcachedir=/tmp/native-symbol-fuzz-cache
```

The guided smoke run passed with four seeds (including real generated ELF and
Mach-O files), 3,833 executions and two new coverage-interesting inputs in about
11 seconds. Fuzz input is capped at 4 MiB and aggregate decoded sections at
16 MiB. The 8 GiB fuzz-process virtual-address-space ceiling accommodates the
instrumented runtime/workers; it is not a production memory recommendation.
The dedicated `native-symbol-spike` workflow runs race tests and this bounded
fuzz smoke with the repository's existing authorization gate. CI does not
assert local performance timings.

## C++ compression and concurrent-worker extension

The owned [C++ source](testdata/native.cpp) generates 10,000 explicit template
instantiations plus `native_leaf`, built with GCC 13.3.0 at `-O0`/`-O2`, DWARF 5,
with plain and zlib variants. Each artifact is inspected in five batches at each
width (1, 2, 4 independent processes), for 140 successful worker inspections,
plus four template-name probes. Index dimensions, function/file/line and build ID
must agree across workers and compressed/uncompressed variants of each build.

```sh
bash docs/adr/0011-experiments/generate-cpp.sh /tmp/native-symbol-cpp
python3 docs/adr/0011-experiments/measure-workers.py /tmp/native-symbol-cpp > /tmp/native-symbol-cpp/results.json
```

| Fixture | File bytes | JSON index bytes | Allocated MiB, width 1 | Sampled aggregate RSS MiB, widths 1 / 2 / 4 |
|---|---:|---:|---:|---:|
| cpp-o0.so | 3,575,912 | 3,329,167 | 39.38 | 24.71 / 46.44 / 84.40 |
| cpp-o0-zlib.so | 2,139,280 | 3,329,167 | 39.65 | 24.33 / 42.76 / 86.62 |
| cpp-o2.so | 3,501,080 | 2,669,167 | 37.40 | 22.00 / 39.17 / 80.96 |
| cpp-o2-zlib.so | 1,914,328 | 2,669,167 | 37.71 | 21.10 / 42.45 / 78.06 |

Exact hashes, toolchain, timings, counts and template probes are recorded in
[cpp-results.json](cpp-results.json). All builds have 10,001 indexed functions;
`-O0` has 40,003 line ranges and `-O2` has 30,003. The whole-file expansion ratios
for zlib are 1.67x (`-O0`) and 1.83x (`-O2`); these include ELF metadata/alignment,
so they are not exact decoded-debug-section ratios or an expansion ceiling.

RSS is sampled from Linux `/proc/<pid>/status` every approximately 2 ms and
summed across the currently running parser processes. The table is an observed
aggregate maximum, which can miss short peaks; it is not a sum of independent
per-process maxima or a hard RSS limit. Batches launch up to the requested width
without a synchronization barrier. Each worker retains the existing 5-second
CPU / 4-GiB virtual-address-space limits and soft `GOMEMLIMIT=256MiB`; a batch
has a 10-second wall deadline and cleans up remaining workers on any failure.
Wall times include process launch, reading and sampling overhead. Performance
numbers are evidence from this host, not CI thresholds or production quotas.

The template probe resolves `_Z12native_extraILi42EEii` to the existing DWARF
name `native_extra<42>` and a source line in both optimization modes. This does
not implement general C++ demangling: the index still reads `DW_AT_name`.
`native_leaf` includes an always-inline call at `-O2`, but this experiment only
checks the outer function and a line; it does not establish inline-stack
fidelity, abstract-origin resolution or Swift name support. No fixture binary
is executed. The authorized CI job reproduces the measurements and uploads
JSON/toolchain evidence; it does not assert host-specific timing or RSS values.

## Android NDK r27d ARM32 and ARM64

The same 10,000-template fixture was built with NDK r27d (27.3.13750724)
for Android API 21 at `-O0` and `-O2`, in plain and zlib DWARF 5 variants.
The ARM32 target uses ARM instructions (`-marm`). Each architecture passed
140 isolated worker inspections and four template-name probes. Workers
validate the ABI and the GNU build ID independently read from the plain
fixture with `readelf` and require a source line in the generated C++ file.
Both architectures also rejected a wrong ABI and a wrong build ID in direct
CLI checks. The host GCC suite passed with the same worker assertions.

```sh
# Set ANDROID_NDK_HOME to an extracted Linux Android NDK r27d.
for arch in arm arm64; do
  out="/tmp/native-symbol-ndk-$arch"
  bash docs/adr/0011-experiments/generate-cpp.sh "$out" "$ANDROID_NDK_HOME" "$arch"
  python3 docs/adr/0011-experiments/measure-workers.py "$out" "$arch" > "$out/results.json"
done
```

| Architecture | Fixture | File bytes | JSON index bytes | Allocated MiB, width 1 | Median inspection ms, width 1 | Sampled aggregate RSS MiB, widths 1 / 2 / 4 |
|---|---|---:|---:|---:|---:|---:|
| arm | cpp-o0.so | 3,425,040 | 5,166,604 | 54.8 | 76.9 | 35.3 / 68.9 / 130.9 |
| arm | cpp-o0-zlib.so | 2,002,192 | 5,166,604 | 55.3 | 50.9 | 34.6 / 65.2 / 125.1 |
| arm | cpp-o2.so | 3,301,216 | 3,191,206 | 37.7 | 32.7 | 24.3 / 46.9 / 90.1 |
| arm | cpp-o2-zlib.so | 1,840,584 | 3,191,206 | 38.2 | 40.4 | 23.9 / 45.0 / 88.6 |
| arm64 | cpp-o0.so | 3,852,680 | 5,309,300 | 54.9 | 45.8 | 36.0 / 70.3 / 130.5 |
| arm64 | cpp-o0-zlib.so | 2,526,080 | 5,309,300 | 55.2 | 52.1 | 35.3 / 67.1 / 134.6 |
| arm64 | cpp-o2.so | 3,718,672 | 1,996,108 | 26.7 | 24.9 | 15.6 / 30.8 / 64.6 |
| arm64 | cpp-o2-zlib.so | 2,338,360 | 1,996,108 | 27.1 | 33.3 | 15.6 / 33.1 / 57.2 |

[ARM32 results](ndk-arm-results.json) and [ARM64 results](ndk-arm64-results.json)
include the toolchain, hashes and worker metrics. Identical index sizes across
zlib variants and similar allocation volumes show that upload bytes alone
understate indexing cost. The ARM64 `-O0` zlib fixture allocated about 55 MiB per
inspection and reached about 135 MiB of sampled aggregate RSS at width four.
These measurements apply to this host and fixture family.

For both `-O2` builds, the NDK's `llvm-addr2line -f -i` reports
`_Z13native_inlinei` at line 7 followed by `native_leaf` at line 11. At the same
address the inspector reports `native_leaf` with line 7. This identifies a
specific inline attribution gap for the production index. Real Android tombstones and larger application artifacts remain to be measured.

## Larger Android artifacts, Thumb and separate debug files

The NDK recipe also builds 25,000-template ARM32 Thumb and ARM64 shared
objects at both optimization levels. Each build produces a full ELF, a
full ELF with zlib DWARF, a stripped executable image and a separate debug
file. The worker run verifies that the stripped image has no usable DWARF,
then compares function, file, line, build ID and index dimensions across
the three debug-bearing artifacts. For Thumb, the harness obtains the
odd-valued symbol from `readelf` and clears its instruction-state bit when
constructing the code PC. The inspector still consumes the Android relative
code PC directly.

```sh
for target in arm-thumb arm64; do
  out="/tmp/native-symbol-ndk-25000-$target"
  NATIVE_SYMBOL_TEMPLATE_COUNT=25000 \
    bash docs/adr/0011-experiments/generate-cpp.sh "$out" "$ANDROID_NDK_HOME" "$target"
  python3 docs/adr/0011-experiments/measure-workers.py "$out" "$target" --separate-debug > "$out/results.json"
done
```

The [Thumb report](ndk-25000-arm-thumb-results.json) and
[ARM64 report](ndk-25000-arm64-results.json) contain 420 worker inspections
and 12 template-name probes. At `-O0` the full files were 7.8 and 9.3 MiB,
with indexes of about 12.7 MiB and about 175,000 line ranges. The same
recipe with `NATIVE_SYMBOL_TEMPLATE_COUNT=30000` rejected both `-O0` builds
at the 200,000 line-range cap. All 12 debug-bearing 25,000-template
artifacts passed additional CLI checks with 16 MiB raw-file and 32 MiB
decoded-section budgets. This workload increases size and range count on
owned fixture code. The Android SDK sample at `94649af` generates SIGABRT
from Kotlin and lacks an application JNI module. A representative Android
release component with unstripped native libraries is measured below.
End-to-end validation with a real tombstone belongs to Android level 2 (#441).

## Public Android release references

Measurements use two public native Android components alongside the owned
fixtures. The [reference report](android-release-reference-results.json)
records build IDs, SHA-256 digests, independent NDK LLVM lookups and five
isolated inspections per configuration. The ELF files were read as data.

- **SDL 3.2.24.** A local NDK r27d `RelWithDebInfo` build of the
  [upstream release](https://github.com/libsdl-org/SDL/releases/tag/release-3.2.24)
  produced 6.8 MiB ARM32 and 8.7 MiB ARM64 libraries. The full, zlib and
  separate-debug variants fit the raw and decoded budgets. All six hit the
  200,000-entry traversal cap. NDK `llvm-dwarfdump` counted 207,522 ARM32
  and 261,852 ARM64 records including null entries.
- **Flutter 3.29.3.** The official [engine revision](https://github.com/flutter/flutter/blob/3.29.3/bin/internal/engine.version)
  shipped unstripped `libflutter.so` members of 143.0 MiB ARM32 and 156.0 MiB
  ARM64 in its [Android symbol bundles](https://github.com/flutter/flutter/wiki/Crashes/ab0cae2313582be49e9e7031735107c32ddab37d).
  The 16 MiB raw limit rejected both before reading the file with about
  3.5 MiB peak RSS. With diagnostic raw and decoded overrides, both later
  exceeded the DWARF entry limit and the ARM64 attempt reached 372 MiB peak
  RSS. NDK LLVM independently resolved `JNI_OnLoad` to `library_loader.cc:12`
  in both files.

For SDL, a temporary copy of the inspector raised only the DWARF traversal
cap to 300,000 entries. The function and line interval caps stayed at
200,000 each. All six variants then agreed with NDK LLVM on
`SDL_CreateWindow` at `SDL_video.c:2562`. They produced 9.6–10.0 MiB JSON
indexes, with median inspection times of 132–175 ms and up to 73 MiB
single-worker peak RSS. The separate debug members kept the GNU build ID
and index of the full member. Both stripped libraries returned the
missing-DWARF error. This supports a distinct entry budget and keeping
the early raw-file rejection for the pilot.

The Flutter bundle URL is
`https://storage.googleapis.com/flutter_infra_release/flutter/ENGINE/android-ABI-release/symbols.zip`,
where `ENGINE=cf56914b326edb0ccb123ffdc60f00060bd513fa` and `ABI` is `arm` or
`arm64`. Extract just `libflutter.so` for an inspection. For SDL, build tag
`release-3.2.24` with the NDK CMake toolchain:

```sh
for abi in armeabi-v7a arm64-v8a; do
  cmake -S "$SDL_SRC" -B "/tmp/sdl-$abi" -G Ninja \
    -DCMAKE_TOOLCHAIN_FILE="$ANDROID_NDK_HOME/build/cmake/android.toolchain.cmake" \
    -DANDROID_ABI="$abi" -DANDROID_PLATFORM=android-21 \
    -DCMAKE_BUILD_TYPE=RelWithDebInfo -DSDL_SHARED=ON -DSDL_STATIC=OFF \
    -DSDL_TESTS=OFF -DSDL_TEST_LIBRARY=OFF
  cmake --build "/tmp/sdl-$abi" --target SDL3-shared
done
```

Find the probe's code PC and build ID with `readelf -W --dyn-syms` and
`readelf -n`, then compare `llvm-addr2line -f -i` with `inspect` at the same
PC. Clear the low state bit of an ARM Thumb symbol when deriving its code
PC. Use `-max-file-bytes 16777216 -max-decoded-bytes 33554432` for the pilot
probe. To reproduce the diagnostic, build a temporary copy of the
inspector changing only the `entries > budget.MaxEntries` guard in
`makeIndex` to `entries > 300000`. Use `llvm-objcopy --only-keep-debug`,
`--compress-debug-sections=zlib` and `--strip-debug` to generate variants.

## Xcode executable and dSYM pairs

Run on macOS ARM64 with Xcode selected:

```sh
python3 docs/adr/0011-experiments/measure-dsym.py /tmp/native-symbol-dsym
```

The job builds an optimized universal macOS executable and an ARM64 iOS
simulator executable, compares their slice UUIDs against the paired dSYMs,
then uses Xcode's `lipo` to extract universal members. The ARM64 macOS
lookup uses the PC and positive ASLR slide reported by the running owned
fixture. The x86_64 and simulator lookups apply the same slide as a synthetic
input. All require function/file/line and rejection of wrong UUID and
architecture. An initial pass used
[Xcode 16.4, build 16F6](https://github.com/fuseone-io/fusescope/actions/runs/46288435667).
A real iOS crash through the collector remains an acceptance test.

The [expanded run](https://github.com/fuseone-io/fusescope/actions/runs/46291071716)
resolved five fixture/architecture pairs. The optimized 10,000-template
C++ member was 3.1 MiB with a 2.0 MiB JSON index. Its 21 worker runs
at widths 1, 2 and 4 reached 27.1 MiB of maximum individual peak RSS,
measured with `/usr/bin/time -l`. The Swift fixture resolved `swiftProbe`
to `dsym.swift:3`, with the probe located independently through `nm` and
`swift-demangle`. The [Xcode report](xcode-results.json) contains hashes,
UUIDs, per-width timings and memory measurements.

## Pilot admission decision and index design

Store a versioned, immutable per-build index with interned file and function
names, sorted address intervals and shared inline-chain records. A lookup
returns the innermost function with its execution line, then its callers
with their call-site locations. Resolve `DW_AT_abstract_origin`,
`DW_AT_specification` and `DW_AT_call_file`/`DW_AT_call_line` during indexing.
Preserve a linkage name when available and keep general C++/Swift demangling
outside the first implementation. Where inline attribution is unavailable,
return the concrete frame with an unresolved source location. Keep compiler-derived
identities separate from content digests and provenance, as in ADR 0011.

The pilot input allowlist is little-endian ELF64 AArch64 and ELF32 ARM
(including Thumb, using code PCs), with GNU build ID and plain or standard
zlib DWARF 4/5. For Apple use thin ARM64/x86_64 Mach-O members with UUID
and plain DWARF, limited to the Xcode versions and DWARF variants verified
in CI. Extract universal slices on the uploader. Reassess GNU `.zdebug`,
zstd, big endian, split DWARF and archive intake separately.

| Resource | Pilot limit |
|---|---:|
| Raw member / declared decoded sections | 16 MiB / 32 MiB |
| ELF/Mach-O headers | 4,096 |
| DWARF entry traversal | 300,000 |
| Function intervals and line intervals | 200,000 each |
| Serialized index | 16 MiB |
| Worker CPU / elapsed time | 5 s / 10 s |
| Worker hard memory limit | 256 MiB in an isolated process cgroup |
| Concurrent workers | 1 per pilot pod, increased only after capacity tests |

The prototype enforces file/header/range limits and the experiment uses OS
CPU/time limits. The hard memory and serialized-index caps above are P2
requirements and must be exercised with load and cleanup tests. The public
Android and Xcode measurements inform the allowlist and budgets. The
maintainer approved the 300,000-entry traversal cap, the 200,000 caps on
function and line intervals, and the 16 MiB raw and 32 MiB decoded ceilings
for the pilot. The reference report preserves the earlier inspector's
200,000-entry baseline and the separate 300,000-entry diagnostic.

## Supported evidence and P2 handoff

- Tested: little-endian ELF64 x86_64 and ELF32 x86, DWARF 4/5, standard ELF zlib compression,
  separate debug files, GNU build IDs; NDK ARM32 and ARM64 shared objects
  with DWARF 5, Thumb code PCs and separate debug files; thin Mach-O64 ARM64 with embedded Go
  DWARF and UUID; identity/ABI mismatch, slide underflow, truncated metadata,
  symbol count/size bombs and missing debug information.
- Deferred formats and fidelity work include oversized Android engine
  members, big-endian inputs,
  runtime universal archive intake, legacy GNU `.zdebug`, zstd, C++/Swift demangling,
  optimized/inline-frame fidelity or supplementary/split DWARF. Unsupported
  envelopes in the prototype are rejected, not advertised as production support.
- Xcode-generated dSYMs validate UUID/architecture and ASLR normalization on
  the macOS and simulator fixtures. A real iOS crash on the collector path
  remains necessary for F/G acceptance.
- Carry the approved admission limits and optimized inline reference into
  the production index work. Retain rejection and fuzz tests when moving
  adapters into the shared implementation.
- Candidate digest/context verification, stripped-binary validation,
  organization isolation, quotas, admin deletion warnings, index lifecycle,
  collector intake and actual Gradle upload are P2/P3 and #441 work. This CLI's
  declared build ID or UUID is not proof that an uploader owns a binary.

P1 evidence and the pilot admission decision are recorded here for review
with the stacked ADR and experiment PRs.

## Backend index worker and retention

The backend derives version 1 indexes in a subprocess. Admission requires a
delegated Linux cgroup v2 with memory accounting and support for starting a
process in that cgroup. The worker checks the memory and swap limits before
reading a binary. The backend allows one worker at a time and applies the pilot
CPU and elapsed-time limits. The P3 collector intake will supply the delegated
cgroup path when admitting an upload.

The backend periodically removes detached native objects after an hour of grace.
Live candidates expire only when the deployment sets a positive
`nativeartifacts.retention` duration. The pilot setting applies within every
organization. Organization-specific retention and its administrative audit are
part of the management path.
