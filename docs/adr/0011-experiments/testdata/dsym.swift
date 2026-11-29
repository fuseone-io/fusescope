@inline(never)
public func swiftProbe(_ value: Int) -> Int {
    return value &* 3 &+ 17
}

print(swiftProbe(Int(CommandLine.argc)))
