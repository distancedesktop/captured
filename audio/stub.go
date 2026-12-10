//go:build !linux && !darwin && !windows

package audio

func open(string) (Source, error) { return nil, ErrUnsupported }

func devices() ([]Device, error) { return nil, ErrUnsupported }
