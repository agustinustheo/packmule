//go:build !linux

package diskio

// ReadPressure reports no disk pressure: only Linux has it.
func (h Host) ReadPressure() (Pressure, bool) { return Pressure{}, false }

// Check has no host checks outside Linux.
func (h Host) Check() []Finding { return nil }
