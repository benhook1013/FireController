package main

import (
	"context"

	"github.com/FireController-FireDevOps/FireController/internal/instancehealth"
	"github.com/FireController-FireDevOps/FireController/internal/reviewexec"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
)

// The GitHub reader must keep every BranchCIReader method: the assertion in
// branchCIReaders would otherwise drop it silently and watch nothing.
var _ instancehealth.BranchCIReader = (*reviewprovider.GitHub)(nil)

// branchCIReaders gives the health monitor each project's GitHub reader: the
// source reader of the review capability that project is configured with.
// A project without a review configuration has no reader, and its watched
// branches stay as they are until it gets one.
func branchCIReaders(execution *reviewexec.Engine, drivers map[string]reviewexec.Driver) func(context.Context, string) instancehealth.BranchCIReader {
	return func(ctx context.Context, project string) instancehealth.BranchCIReader {
		configured, err := execution.MergeGateProject(ctx, project)
		if err != nil {
			return nil
		}
		provider, ok := drivers[configured.Configuration.CapabilityID].(sourceReaderProvider)
		if !ok {
			return nil
		}
		reader, _ := provider.SourceReader().(instancehealth.BranchCIReader)
		return reader
	}
}
