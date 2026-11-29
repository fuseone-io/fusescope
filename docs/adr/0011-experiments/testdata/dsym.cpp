#include <mach-o/dyld.h>
#include <cstdio>

extern "C" __attribute__((noinline)) int dsym_probe(int value) {
    return value * 3 + 17;
}

int main(int argc, char**) {
    std::printf("%p 0x%llx %d\n", reinterpret_cast<void*>(&dsym_probe),
                static_cast<unsigned long long>(_dyld_get_image_vmaddr_slide(0)),
                dsym_probe(argc));
}
