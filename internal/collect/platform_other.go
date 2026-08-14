//go:build !linux

package collect

// The service only ever runs on Linux. These stubs exist so the package still
// builds on a developer machine for a quick compile or test run.

func diskMeter(string) *Meter { return nil }

func kernel() string { return "unknown" }
