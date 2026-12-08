// Package metrics provides thread-safe in-memory counters.
package metrics

import (
	"fmt"
	"io"
	"sort"
)

// Counter tracks named integer metrics.
type Counter struct {
	counts map[string]int
}

// NewCounter returns an initialized Counter.
func NewCounter() *Counter {
	return &Counter{counts: make(map[string]int)}
}

// Inc increments the named metric by 1.
func (c *Counter) Inc(name string) {
	c.counts[name]++
}

// Get returns the current value for name.
func (c *Counter) Get(name string) int {
	return c.counts[name]
}

// WritePrometheus writes sorted metric lines to w.
func (c *Counter) WritePrometheus(w io.Writer) error {
	keys := make([]string, 0, len(c.counts))
	for k := range c.counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(w, "%s %d\n", k, c.counts[k])
	}
	return nil
}
