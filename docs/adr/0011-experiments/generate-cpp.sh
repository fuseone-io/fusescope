#!/usr/bin/env bash
set -euo pipefail
experiment_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
output_dir=${1:?usage: generate-cpp.sh OUTPUT_DIRECTORY [NDK_DIRECTORY arm|arm-thumb|arm64]}
mkdir -p -- "$output_dir"
output_dir=$(cd -- "$output_dir" && pwd)
template_count=${NATIVE_SYMBOL_TEMPLATE_COUNT:-10000}
python3 - "$experiment_dir/testdata/native.cpp" "$output_dir/large-native.cpp" "$template_count" <<'PY'
from pathlib import Path
import sys
source = Path(sys.argv[1]).read_text()
source += "\n".join(f"template int native_extra<{index}>(int);" for index in range(int(sys.argv[3])))
Path(sys.argv[2]).write_text(source + "\n")
PY
compiler=g++
objcopy=objcopy
linker_flags=(-Wl,-Ttext-segment=0x200000)
if (( $# > 1 )); then
  ndk_bin=$2/toolchains/llvm/prebuilt/linux-x86_64/bin
  case ${3:-} in
    arm) compiler=$ndk_bin/armv7a-linux-androideabi21-clang++
         linker_flags=(-marm) ;;
    arm-thumb) compiler=$ndk_bin/armv7a-linux-androideabi21-clang++
               linker_flags=(-mthumb) ;;
    arm64) compiler=$ndk_bin/aarch64-linux-android21-clang++
           linker_flags=() ;;
    *) echo "expected arm, arm-thumb or arm64 with NDK_DIRECTORY" >&2; exit 1 ;;
  esac
  objcopy=$ndk_bin/llvm-objcopy
fi
for optimization in 0 2; do
  "$compiler" -shared -fPIC "-O$optimization" -g -gdwarf-5 -Wl,--build-id=sha1 \
    "${linker_flags[@]}" -o "$output_dir/cpp-o$optimization.so" "$output_dir/large-native.cpp"
  input="$output_dir/cpp-o$optimization.so"
  "$objcopy" --compress-debug-sections=zlib "$input" "$output_dir/cpp-o$optimization-zlib.so"
  if (( $# > 1 )); then
    "$objcopy" --only-keep-debug "$input" "$output_dir/cpp-o$optimization.debug"
    "$objcopy" --strip-debug "$input" "$output_dir/cpp-o$optimization-stripped.so"
  fi
done
GOTOOLCHAIN=go1.26.10 go build -o "$output_dir/inspect" "$experiment_dir"
{
  printf 'C++ template instantiations: %s\n' "$template_count"
  if (( $# > 1 )); then
    cat "$2/source.properties"
    printf 'Android API 21, architecture %s\n' "$3"
  fi
  "$compiler" --version | sed -n '1p'
  "$objcopy" --version | sed -n '1p'
  GOTOOLCHAIN=go1.26.10 go version
  uname -srmo
} > "$output_dir/toolchain.txt"
