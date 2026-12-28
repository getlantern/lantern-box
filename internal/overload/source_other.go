//go:build !linux

package overload

type unsupportedSource struct{}

func newSystemSource() source { return unsupportedSource{} }

func (unsupportedSource) read() (sample, error) { return sample{}, errUnsupported }
func (unsupportedSource) close()                {}
