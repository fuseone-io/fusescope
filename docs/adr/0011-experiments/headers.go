package main

import (
	"github.com/fuseone-io/fusescope/pkg/errors"
	"github.com/fuseone-io/fusescope/pkg/nativeartifact/binformat"
)

type limits = binformat.Limits

func defaultLimits() limits {
	return limits{MaxFile: 32 << 20, MaxDecoded: 64 << 20, MaxHeaders: 4096, MaxEntries: 200000}
}

func reject(format string, args ...any) error {
	return errors.NewInvalidInputf(errors.CodeInvalidInput, format, args...)
}

func within(offset, size, length uint64) bool { return binformat.Within(offset, size, length) }

func preflight(data []byte, budget limits) (string, error) {
	return binformat.Preflight(data, budget)
}

func checkELF(data []byte, budget limits) error {
	return binformat.CheckELF(data, budget)
}
