package jobs

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// Job declares one background job. A host collects the declarations while it
// is built and hands them to StartJobs once it is ready, so a host that fails
// to start has run no job.
type Job struct {
	Name string
	Run  func(context.Context) error
	// Worker marks a job that Settle waits for, as StartWorker does.
	Worker bool
}

// Worker declares a job that Settle waits for.
func Worker(name string, run func(context.Context) error) Job {
	return Job{Name: name, Run: run, Worker: true}
}

// StartJobs starts the declared jobs in name order, so the order does not
// depend on how the host collected them.
func (s *Supervisor) StartJobs(declared []Job) error {
	ordered := slices.Clone(declared)
	slices.SortStableFunc(ordered, func(a, b Job) int { return strings.Compare(a.Name, b.Name) })
	for _, job := range ordered {
		start := s.Start
		if job.Worker {
			start = s.StartWorker
		}
		if err := start(job.Name, job.Run); err != nil {
			return fmt.Errorf("starting background job %s: %w", job.Name, err)
		}
	}
	return nil
}
