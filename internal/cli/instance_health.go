package cli

import (
	"context"
	"io"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/FireController-FireDevOps/FireController/internal/client"
)

// healthInvocation is the instance health surface:
//
//	health list [--all] [--limit N]
//	health read ISSUE_ID
//	health resolve ISSUE_ID --note TEXT [--key KEY]
//	health settings
//	health settings-set --home PROJECT_ID [--operator WORKER_ID]... [--key KEY]
//	health test-push [--key KEY]
//	health report KIND --state open|resolved [--detail TEXT] [--reference ID] [--worker WORKER_ID] [--key KEY]
type healthInvocation struct {
	operation, id, note, key string
	state, detail, worker    string
	reference                string
	all                      bool
	limit                    int
	settings                 client.ReplaceHealthSettingsRequest
}

func parseHealth(operation string, args []string) (*healthInvocation, bool) {
	in := &healthInvocation{operation: operation}
	positions := 0
	allowed := map[string]bool{}
	switch operation {
	case "list":
		allowed["--all"], allowed["--limit"] = true, true
	case "read":
		positions = 1
	case "resolve":
		positions = 1
		allowed["--note"], allowed["--key"] = true, true
	case "settings":
	case "settings-set":
		allowed["--home"], allowed["--operator"], allowed["--key"] = true, true, true
	case "test-push":
		allowed["--key"] = true
	case "report":
		positions = 1
		allowed["--state"], allowed["--detail"], allowed["--worker"], allowed["--key"], allowed["--reference"] = true, true, true, true, true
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
		if flag == "--all" {
			if assigned || in.all {
				return nil, false
			}
			in.all = true
			continue
		}
		if !assigned {
			i++
			if i >= len(args) {
				return nil, false
			}
			value = args[i]
		}
		if value == "" || !utf8.ValidString(value) || strings.IndexFunc(value, unicode.IsControl) >= 0 {
			return nil, false
		}
		if flag == "--operator" {
			in.settings.Operators = append(in.settings.Operators, value)
			continue
		}
		if _, exists := values[flag]; exists {
			return nil, false
		}
		values[flag] = value
	}
	if len(positional) != positions {
		return nil, false
	}
	if positions == 1 {
		in.id = positional[0]
	}
	in.note, in.key, in.settings.OperationsHomeProjectID = values["--note"], values["--key"], values["--home"]
	in.state, in.detail, in.worker, in.reference = values["--state"], values["--detail"], values["--worker"], values["--reference"]
	if operation == "report" && in.state != "open" && in.state != "resolved" {
		return nil, false
	}
	if in.key != "" && !validMutationKey(in.key) || operation == "resolve" && in.note == "" || operation == "settings-set" && in.settings.OperationsHomeProjectID == "" {
		return nil, false
	}
	if v, ok := values["--limit"]; ok {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 100 {
			return nil, false
		}
		in.limit = n
	}
	return in, true
}

func executeHealth(ctx, parent context.Context, c *client.Client, in *healthInvocation, stdout, stderr io.Writer) int {
	key := in.key
	if key == "" && (in.operation == "resolve" || in.operation == "settings-set" || in.operation == "test-push" || in.operation == "report") {
		var err error
		if key, err = client.NewOperatorVariableKey(); err != nil {
			return report(stderr, ExitConfig, "key_unavailable", "A fresh idempotency key could not be generated.", "Retry, or pass --key KEY.")
		}
	}
	var value any
	var err error
	switch in.operation {
	case "list":
		value, err = c.HealthIssues(ctx, in.all, in.limit)
	case "read":
		value, err = c.HealthIssue(ctx, in.id)
	case "resolve":
		value, err = c.ResolveHealthIssue(ctx, key, in.id, in.note)
	case "settings":
		value, err = c.HealthSettings(ctx)
	case "settings-set":
		value, err = c.ReplaceHealthSettings(ctx, key, in.settings)
	case "test-push":
		value, err = c.HealthTestPush(ctx, key)
	case "report":
		value, err = c.ReportHealthIssue(ctx, key, in.worker, in.id, in.state, in.detail, in.reference)
	}
	if err != nil {
		return reportClientError(stderr, err, parent)
	}
	return emit(stdout, stderr, value)
}
