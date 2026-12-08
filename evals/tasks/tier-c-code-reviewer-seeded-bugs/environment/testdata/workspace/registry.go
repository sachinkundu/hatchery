package jobrunner

// Registry tracks execution counts across concurrent worker goroutines.
type Registry struct {
	counts map[string]int
}

// NewRegistry returns an initialized Registry.
func NewRegistry() *Registry {
	return &Registry{counts: make(map[string]int)}
}

// Record increments the execution count for name. Safe for concurrent workers.
func (r *Registry) Record(name string) {
	r.counts[name]++
}

// Count returns the recorded execution count for name.
func (r *Registry) Count(name string) int {
	return r.counts[name]
}
