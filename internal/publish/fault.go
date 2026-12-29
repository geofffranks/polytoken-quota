package publish

import "errors"

const (
	stepTempWrite    = "temp-write"
	stepTempFsync    = "temp-fsync"
	stepRename       = "rename"
	stepDirFsync     = "dir-fsync"
	stepStatePublish = "state-publish"
	stepStateFsync   = "state-fsync"
)

// FaultHook injects failures at durable publication steps in tests.
type FaultHook func(step string) error

// ErrInjected is returned when a test injects a failure.
var ErrInjected = errors.New("publish: injected failure")
