package cli

import (
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/FireController-FireDevOps/FireController/internal/client"
)

// parseWorkerRoleSet reads `workers role-set --expect-revision N
// (--body TEXT | --body-file PATH) --key KEY [--worker WORKER_ID]`.
func parseWorkerRoleSet(args []string) (*mutationInvocation, bool) {
	call := &mutationInvocation{operation: "workers role-set"}
	allowed := map[string]bool{"--key": true, "--expect-revision": true, "--body": true, "--body-file": true, "--worker": true}
	values := map[string]string{}
	for i := 0; i < len(args); i++ {
		flag, value, assigned := strings.Cut(args[i], "=")
		if !allowed[flag] {
			return nil, false
		}
		if _, duplicate := values[flag]; duplicate {
			return nil, false
		}
		if !assigned {
			i++
			if i >= len(args) {
				return nil, false
			}
			value = args[i]
		}
		if !utf8.ValidString(value) {
			return nil, false
		}
		values[flag] = value
	}
	if !validMutationKey(values["--key"]) {
		return nil, false
	}
	revision, err := strconv.ParseInt(values["--expect-revision"], 10, 64)
	if err != nil {
		return nil, false
	}
	body, literal := values["--body"]
	file, fromFile := values["--body-file"]
	if literal == fromFile {
		return nil, false
	}
	if fromFile {
		var ok bool
		if body, ok = readPrivateTextFile(file, client.MaxRoleBriefBytes); !ok {
			return nil, false
		}
	}
	if worker, ok := values["--worker"]; ok {
		if !validResourceID(worker) {
			return nil, false
		}
		call.targetWorker = worker
	}
	call.key = values["--key"]
	call.roleBrief = client.ReplaceRoleBriefRequest{ExpectedRevision: revision, Body: body}
	return call, client.ValidateRoleBriefRequest(call.roleBrief) == nil
}
