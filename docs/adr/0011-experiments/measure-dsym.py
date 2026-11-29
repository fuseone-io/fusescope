"""Generate and check Xcode dSYMs on a macOS ARM64 runner."""
import argparse
from concurrent.futures import ThreadPoolExecutor
import hashlib
import json
import os
from pathlib import Path
import re
import statistics
import subprocess
import sys
import time


def run(*command):
    return subprocess.check_output(command, text=True, timeout=120)


def uuids(member):
    matches = re.findall(r"UUID: ([\w-]+) \(([^)]+)\)", run("xcrun", "dwarfdump", "--uuid", member))
    return {arch: uuid for uuid, arch in matches}


def find_symbol(executable, arch, function, swift):
    symbols = [fields for line in run("xcrun", "nm", "-arch", arch, executable).splitlines()
               if len(fields := line.split()) == 3 and fields[1] in ("t", "T")]
    if swift:
        candidates = [fields for fields in symbols if fields[-1].startswith("_$s")]
        if not candidates:
            raise RuntimeError(f"no Swift symbols in {executable}")
        names = run("xcrun", "swift-demangle", "--compact",
                    *(fields[-1].removeprefix("_") for fields in candidates)).splitlines()
        matches = [fields for fields, name in zip(candidates, names, strict=True)
                   if f".{function}(" in name and "specialized" not in name]
    else:
        matches = [fields for fields in symbols if fields[-1] == f"_{function}"]
    if len(matches) != 1:
        raise RuntimeError(f"expected one {function} in {executable}, got {matches}")
    address, _, linkage_name = matches[0]
    return int(address, 16), linkage_name


def check(inspector, executable, arch, slide, runtime_pc=None,
          function="dsym_probe", source_file="dsym.cpp", swift=False, measure_workers=False):
    dsym = executable.with_suffix(".dSYM")
    member = dsym / "Contents/Resources/DWARF" / executable.name
    identities = uuids(executable)
    if identities != uuids(member):
        raise RuntimeError(f"executable and dSYM UUIDs differ: {executable}")
    thin = member
    if len(identities) > 1:
        thin = executable.with_name(f"{executable.name}.{arch}.dwarf")
        run("xcrun", "lipo", member, "-thin", arch, "-output", thin)
    address, linkage_name = find_symbol(executable, arch, function, swift)
    observed_pc = runtime_pc if runtime_pc is not None else address + slide
    if observed_pc - slide != address:
        raise RuntimeError(f"unexpected runtime address for {executable} {arch}")
    command = [inspector, "-file", thin, "-kind", "macho_runtime_pc", "-address", hex(observed_pc),
               "-slide", hex(slide), "-arch", arch, "-identity", identities[arch]]
    environment = {**os.environ, "GOMEMLIMIT": "256MiB"}
    result = subprocess.run(command, text=True, capture_output=True, timeout=10, env=environment)
    if result.returncode:
        raise RuntimeError(f"dSYM inspection failed for {executable} {arch}: {result.stderr}")
    sample = json.loads(result.stdout)
    name = sample["Function"]
    if swift and name.lstrip("_").startswith("$s"):
        name = run("xcrun", "swift-demangle", "--compact", name.removeprefix("_")).strip()
    if (function not in name or Path(sample["File"]).name != source_file
            or sample["Line"] <= 0 or sample["LookupAddress"] != address):
        raise RuntimeError(f"unexpected dSYM lookup: {sample}")
    for flag, value, message in (
        ("-arch", "x86_64" if arch == "arm64" else "arm64", "architecture mismatch"),
        ("-identity", "0" * 32, "binary identity mismatch"),
    ):
        wrong_query = [*command, flag, value]
        failed = subprocess.run(wrong_query, text=True, capture_output=True, timeout=10, env=environment)
        if failed.returncode == 0 or message not in failed.stderr:
            raise RuntimeError(f"mismatched {flag} was not rejected: {failed.stderr}")
    report = {"fixture": executable.name, "architectures": identities, "slide": hex(slide),
              "measured_runtime_pc": runtime_pc is not None, "linkage_name": linkage_name,
              "dsym_sha256": hashlib.sha256(thin.read_bytes()).hexdigest(), "inspection": sample}
    if measure_workers:
        if sample["Functions"] < 10000:
            raise RuntimeError(f"large dSYM lost its template ranges: {sample}")
        report["concurrency"] = measure_batches(command, environment, sample)
    return report


def timed_inspection(command, environment, expected):
    result = subprocess.run(["/usr/bin/time", "-l", *command], text=True,
                            capture_output=True, timeout=10, check=True, env=environment)
    sample = json.loads(result.stdout)
    for key in ("Arch", "Identity", "LookupAddress", "Function", "File", "Line", "IndexJSONBytes"):
        if sample[key] != expected[key]:
            raise RuntimeError(f"inconsistent result across workers: {key}")
    rss = re.search(r"(\d+)\s+maximum resident set size", result.stderr)
    if rss is None:
        raise RuntimeError(f"missing resident memory measurement: {result.stderr}")
    return sample["InspectNs"], sample["AllocatedBytes"], int(rss[1])


def measure_batches(command, environment, expected):
    measurements = []
    for width in (1, 2, 4):
        samples = []
        wall_times = []
        for _ in range(3):
            started = time.monotonic_ns()
            with ThreadPoolExecutor(max_workers=width) as pool:
                workers = [pool.submit(timed_inspection, command, environment, expected) for _ in range(width)]
                samples.extend(worker.result() for worker in workers)
            wall_times.append(time.monotonic_ns() - started)
        measurements.append({"width": width, "rounds": 3, "wall_ns_median": statistics.median(wall_times),
                             "inspect_ns_median": statistics.median(m[0] for m in samples),
                             "allocated_bytes_median": statistics.median(m[1] for m in samples),
                             "max_worker_peak_rss_bytes": max(m[2] for m in samples)})
    return measurements


def compile_probe(source, executable, sdk, target):
    compiler = ["xcrun", "--sdk", sdk, "clang++", *target,
                "-isysroot", run("xcrun", "--sdk", sdk, "--show-sdk-path").strip()]
    # dsymutil needs the object named by the linked executable's debug map.
    obj = executable.with_suffix(".o")
    run(*compiler, "-g", "-gdwarf-4", "-O2", "-c", source, "-o", obj)
    run(*compiler, obj, "-o", executable)


def measure(source, root):
    root.mkdir(parents=True, exist_ok=True)
    inspector = root / "inspect"
    run("go", "build", "-o", inspector, source.parent.parent)
    macos = root / "macos-probe"
    slices = []
    for arch in ("arm64", "x86_64"):
        binary = root / f"macos-probe-{arch}"
        compile_probe(source, binary, "macosx", ["-arch", arch])
        slices.append(binary)
    run("xcrun", "lipo", "-create", *slices, "-output", macos)
    run("codesign", "--force", "--sign", "-", macos)
    run("xcrun", "dsymutil", macos, "-o", macos.with_suffix(".dSYM"))
    runtime_pc, slide, _ = run(macos).split()
    slide = int(slide, 16)
    if slide <= 0:
        raise RuntimeError("expected a positive slide from dyld")
    simulator = root / "ios-simulator-probe"
    compile_probe(source, simulator, "iphonesimulator", ["-target", "arm64-apple-ios17.0-simulator"])
    run("xcrun", "dsymutil", simulator, "-o", simulator.with_suffix(".dSYM"))

    generated = root / "dsym.cpp"
    native_source = source.with_name("native.cpp").read_text()
    templates = "\n".join(f"template int native_extra<{index}>(int);" for index in range(10000))
    generated.write_text(f"{source.read_text()}\n{native_source}\n{templates}\n")
    large = root / "macos-large-probe"
    compile_probe(generated, large, "macosx", ["-arch", "arm64"])
    run("xcrun", "dsymutil", large, "-o", large.with_suffix(".dSYM"))

    swift = root / "macos-swift-probe"
    swift_obj = swift.with_suffix(".o")
    run("xcrun", "swiftc", "-O", "-g", "-module-name", "DsymProbe", "-emit-object",
        source.with_suffix(".swift"), "-o", swift_obj)
    run("xcrun", "swiftc", swift_obj, "-o", swift)
    run("xcrun", "dsymutil", swift, "-o", swift.with_suffix(".dSYM"))

    return {"xcode": run("xcodebuild", "-version").splitlines(),
            "fixtures": [check(inspector, macos, "arm64", slide, int(runtime_pc, 16)),
                         check(inspector, macos, "x86_64", slide),
                         check(inspector, simulator, "arm64", slide),
                         check(inspector, large, "arm64", slide, measure_workers=True),
                         check(inspector, swift, "arm64", slide, swift=True,
                               function="swiftProbe", source_file="dsym.swift")]}


if __name__ == "__main__":
    if sys.platform != "darwin" or os.uname().machine != "arm64":
        raise SystemExit("this experiment requires Xcode on macOS ARM64")
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("output_directory", type=Path)
    args = parser.parse_args()
    source = Path(__file__).resolve().with_name("testdata") / "dsym.cpp"
    print(json.dumps(measure(source, args.output_directory.resolve()), indent=2))
