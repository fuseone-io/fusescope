//go:build !linux

package nativeartifact

import (
	"context"

	"github.com/fuseone-io/fusescope/pkg/errors"
)

func runIndexWorker(context.Context, string, BinaryKey, []byte) ([]byte, error) {
	return nil, setIndexWorkerLimits()
}

func setIndexWorkerLimits() error {
	return errors.NewInternalf(errWorkerUnavailable, "isolated native index worker requires Linux")
}
