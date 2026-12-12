package cli

import (
	"context"
	"io"
	"math"
	"strconv"
	"strings"

	"github.com/FireController-FireDevOps/FireController/internal/client"
)

// rolesInvocation is the project roles surface:
//
//	roles list
//	roles set NAME WORKER_ID --expect-revision N [--key KEY]
//	roles set NAME --vacate --expect-revision N [--key KEY]
//	roles history NAME [--limit N] [--cursor CURSOR]
type rolesInvocation struct {
	operation, role, worker, key string
	expected                     int64
	page                         client.PageOptions
}

func parseRoles(operation string, args []string) (*rolesInvocation, bool) {
	in := &rolesInvocation{operation: operation, expected: -1}
	allowed := map[string]bool{}
	switch operation {
	case "list":
	case "set":
		allowed["--expect-revision"], allowed["--key"], allowed["--vacate"] = true, true, true
	case "history":
		allowed["--limit"], allowed["--cursor"] = true, true
	default:
		return nil, false
	}
	values := map[string]string{}
	var positional []string
	for i := 0; i < len(args); i++ {
		flag, value, assigned := strings.Cut(args[i], "=")
		if !allowed[flag] {
			positional = append(positional, args[i])
			continue
		}
		if _, exists := values[flag]; exists {
			return nil, false
		}
		if flag == "--vacate" {
			if assigned {
				return nil, false
			}
			values[flag] = "true"
			continue
		}
		if !assigned {
			i++
			if i >= len(args) {
				return nil, false
			}
			value = args[i]
		}
		if value == "" || value != strings.TrimSpace(value) || len(value) > 4096 {
			return nil, false
		}
		values[flag] = value
	}
	_, vacate := values["--vacate"]
	if operation == "list" {
		return in, len(positional) == 0
	}
	if operation == "history" {
		if len(positional) != 1 || !client.ValidRoleName(positional[0]) {
			return nil, false
		}
		in.role = positional[0]
		in.page.Limit = 25
		if v, ok := values["--limit"]; ok {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > 100 {
				return nil, false
			}
			in.page.Limit = n
		}
		in.page.Cursor = values["--cursor"]
		return in, true
	}
	if vacate && len(positional) != 1 || !vacate && len(positional) != 2 || !client.ValidRoleName(positional[0]) {
		return nil, false
	}
	in.role = positional[0]
	if !vacate {
		in.worker = positional[1]
		if !client.ValidID(in.worker) {
			return nil, false
		}
	}
	v, ok := values["--expect-revision"]
	n, err := strconv.ParseInt(v, 10, 64)
	if !ok || err != nil || n < 0 || n == math.MaxInt64 {
		return nil, false
	}
	in.expected = n
	if v, ok := values["--key"]; ok {
		if !validMutationKey(v) {
			return nil, false
		}
		in.key = v
	}
	return in, true
}

func executeRoles(ctx, parent context.Context, c *client.Client, in *rolesInvocation, stdout, stderr io.Writer) int {
	var value any
	var err error
	switch in.operation {
	case "list":
		value, err = c.ProjectRoles(ctx)
	case "history":
		value, err = c.ProjectRoleHistory(ctx, in.role, in.page)
	case "set":
		key := in.key
		if key == "" {
			if key, err = client.NewOperatorVariableKey(); err != nil {
				return report(stderr, ExitConfig, "key_unavailable", "A fresh idempotency key could not be generated.", "Retry, or pass --key KEY.")
			}
		}
		value, err = c.SetProjectRole(ctx, key, in.role, client.SetProjectRoleRequest{ExpectedRevision: in.expected, WorkerID: in.worker})
	}
	if err != nil {
		return reportClientError(stderr, err, parent)
	}
	return emit(stdout, stderr, value)
}
