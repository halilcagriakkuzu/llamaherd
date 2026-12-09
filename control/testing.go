package control

// SetTotalVramForTesting makes TotalVramMB report mb (0 = no GPU) until the
// returned restore func is called. For tests of code that depends on the
// pre-flight guard; production code never calls it.
func SetTotalVramForTesting(mb int) (restore func()) {
	prev := vramProbe
	vramProbe = func() int { return mb }
	return func() { vramProbe = prev }
}

// SetTotalRAMForTesting makes the guard's system RAM query report mb (0 =
// unknown) until the returned restore func is called.
func SetTotalRAMForTesting(mb int) (restore func()) {
	prev := ramProbe
	ramProbe = func() int { return mb }
	return func() { ramProbe = prev }
}
