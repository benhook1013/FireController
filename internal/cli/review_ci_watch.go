package cli

import (
	"strconv"
	"strings"

	"github.com/FireController-FireDevOps/FireController/internal/client"
)

type ciWatchInvocation struct {
	targets []client.CIWatchTarget
	seconds int
}

func parseCIWatch(args []string) (*ciWatchInvocation, bool) {
	call := &ciWatchInvocation{seconds: client.CIWatchDefaultSeconds}
	waitSet := false
	after := map[int64]string{}
	workflows := map[int64][]int64{}
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		args = append([]string{"--pr"}, args...)
	}
	for i := 0; i < len(args); i++ {
		flag, raw, assigned := strings.Cut(args[i], "=")
		if flag != "--pr" && flag != "--target" && flag != "--wait-seconds" && flag != "--after-observation" && flag != "--failure-workflow" {
			return nil, false
		}
		if !assigned {
			i++
			if i >= len(args) {
				return nil, false
			}
			raw = args[i]
		}
		if flag == "--wait-seconds" {
			n, err := strconv.Atoi(raw)
			if waitSet || err != nil || strconv.Itoa(n) != raw || client.ValidateReviewOperationWait(n) != nil {
				return nil, false
			}
			call.seconds, waitSet = n, true
			continue
		}
		parts := strings.Split(raw, ":")
		if flag == "--after-observation" || flag == "--failure-workflow" {
			if len(parts) != 2 {
				return nil, false
			}
			number, err := strconv.ParseInt(parts[0], 10, 64)
			if err != nil || strconv.FormatInt(number, 10) != parts[0] || parts[1] == "" {
				return nil, false
			}
			if flag == "--after-observation" {
				if after[number] != "" {
					return nil, false
				}
				after[number] = parts[1]
			} else {
				id, err := strconv.ParseInt(parts[1], 10, 64)
				if err != nil || strconv.FormatInt(id, 10) != parts[1] || id <= 0 {
					return nil, false
				}
				workflows[number] = append(workflows[number], id)
			}
			continue
		}
		if flag == "--pr" && len(parts) != 1 || flag == "--target" && (len(parts) < 1 || len(parts) > 3) {
			return nil, false
		}
		number, err := strconv.ParseInt(parts[0], 10, 64)
		if err != nil || strconv.FormatInt(number, 10) != parts[0] || len(parts) == 3 && parts[2] == "" {
			return nil, false
		}
		target := client.CIWatchTarget{PullNumber: number}
		if len(parts) > 1 {
			if parts[1] == "" {
				return nil, false
			}
			target.HeadSHA = parts[1]
		}
		if len(parts) == 3 {
			target.BaseSHA = parts[2]
		}
		call.targets = append(call.targets, target)
	}
	for i := range call.targets {
		call.targets[i].AfterObservationKey = after[call.targets[i].PullNumber]
		delete(after, call.targets[i].PullNumber)
		call.targets[i].FailureWorkflowIDs = workflows[call.targets[i].PullNumber]
		delete(workflows, call.targets[i].PullNumber)
	}
	if len(after) != 0 || len(workflows) != 0 {
		return nil, false
	}
	return call, client.ValidateCIWatchCLITargets(call.targets) == nil
}
