//go:build !linux

package runner

// watchTTYUevents: no kernel uevents off Linux; CheckBoards' poll covers it.
func watchTTYUevents(kick chan<- struct{}, removed func(major, minor int)) {}
