//go:build !linux

package api_test

import "testing"

// openWatch is a no-op outside Linux, where inotify is unavailable.
// Pagination results are still checked; open tracking is not.
type openWatch struct{}

func newOpenWatch(_ *testing.T, _ string) *openWatch {
	return &openWatch{}
}

func (w *openWatch) assertNotOpened(_ *testing.T) {}

func (w *openWatch) assertOpened(_ *testing.T) {}
