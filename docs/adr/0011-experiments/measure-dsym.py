"""Generate and check Xcode dSYMs on a macOS ARM64 runner."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys


def run(*command):
    return subprocess.check_output(command, text=True, timeout=120)


def uuids(member):
    matches = re.findall(r"UUID: ([\w-]+) \(([^)]+)\)", run("xcrun", "dwarfdump", "--uuid", member))
    return {arch: uuid for uuid, arch in matches}


def extract_and_check(inspector, executable, dsym, arch, slide, runtime_pc=None):
    member = dsym / "Contents/Resources/DWARF" / executable.name
    identities = uuids(executable)
    if identities != uuids(member):
        raise RuntimeError(f"executable and dSYM UUIDs differ: {executable}")
    thin = member
    if len(identities) > 1:
        thin = executable.with_name(f"{executable.name}.{arch}.dwarf")
        run("xcrun", "lipo", member, "-thin", arch, "-output", thin)
    symbol = next(line.split()[0] for line in run("xcrun", "nm", "-arch", arch, executable).splitlines()
                  if line.split()[-1:] == ["_dsym_probe"])
    address = int(symbol, 16)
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
    if (sample["Function"] != "dsym_probe" or Path(sample["File"]).name != "dsym.cpp"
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
    return {"fixture": executable.name, "architectures": identities, "slide": hex(slide),
            "measured_runtime_pc": runtime_pc is not None,
            "dsym_sha256": hashlib.sha256(thin.read_bytes()).hexdigest(), "inspection": sample}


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
    macos_dsym = root / "macos-probe.dSYM"
    slices = []
    for arch in ("arm64", "x86_64"):
        binary = root / f"macos-probe-{arch}"
        compile_probe(source, binary, "macosx", ["-arch", arch])
        slices.append(binary)
    run("xcrun", "lipo", "-create", *slices, "-output", macos)
    run("codesign", "--force", "--sign", "-", macos)
    run("xcrun", "dsymutil", macos, "-o", macos_dsym)
    runtime_pc, slide, _ = run(macos).split()
    slide = int(slide, 16)
    if slide <= 0:
        raise RuntimeError("expected a positive slide from dyld")
    simulator = root / "ios-simulator-probe"
    simulator_dsym = root / "ios-simulator-probe.dSYM"
    compile_probe(source, simulator, "iphonesimulator", ["-target", "arm64-apple-ios17.0-simulator"])
    run("xcrun", "dsymutil", simulator, "-o", simulator_dsym)
    return {"xcode": run("xcodebuild", "-version").splitlines(),
            "fixtures": [extract_and_check(inspector, macos, macos_dsym, "arm64", slide, int(runtime_pc, 16)),
                         extract_and_check(inspector, macos, macos_dsym, "x86_64", slide),
                         extract_and_check(inspector, simulator, simulator_dsym, "arm64", slide)]}


if __name__ == "__main__":
    if sys.platform != "darwin" or os.uname().machine != "arm64":
        raise SystemExit("this experiment requires Xcode on macOS ARM64")
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("output_directory", type=Path)
    args = parser.parse_args()
    source = Path(__file__).resolve().with_name("testdata") / "dsym.cpp"
    print(json.dumps(measure(source, args.output_directory.resolve()), indent=2))
