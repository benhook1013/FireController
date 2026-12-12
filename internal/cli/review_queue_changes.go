package cli

import (
	"context"
	"encoding/json"
	"io"
	"strconv"
	"strings"

	"github.com/FireController-FireDevOps/FireController/internal/client"
)

type reviewQueueChangeInvocation struct {
	action, key string
	input       client.ReviewQueueChange
}

func parseReviewQueueChange(call invocation, args []string) (invocation, bool) {
	if len(args) < 1 {
		return call, false
	}
	parseNumber := func(s string) (int64, bool) {
		n, err := strconv.ParseInt(s, 10, 64)
		return n, err == nil && n > 0 && strconv.FormatInt(n, 10) == s
	}
	in := &reviewQueueChangeInvocation{action: strings.TrimPrefix(call.subcommand, "queue-")}
	start := 0
	if in.action != "reorder" {
		number, ok := parseNumber(args[0])
		if !ok {
			return call, false
		}
		in.input.PullNumber = number
		start = 1
	}
	seen := map[string]bool{}
	for i := start; i < len(args); i++ {
		flag, value, assigned := strings.Cut(args[i], "=")
		allowed := flag == "--expect-config" || flag == "--key"
		switch in.action {
		case "reorder":
			allowed = allowed || flag == "--order"
		case "remove":
			allowed = allowed || flag == "--reason"
		default:
			allowed = allowed || flag == "--before" || flag == "--after" || flag == "--first" || flag == "--last"
			if in.action == "add" {
				allowed = allowed || queueAddRoundFlags[flag] != ""
			}
		}
		if !allowed || seen[flag] {
			return call, false
		}
		seen[flag] = true
		if flag == "--review-closed" || flag == "--hosted-closed" || flag == "--cli-closed" {
			if assigned {
				return call, false
			}
			if flag == "--review-closed" {
				in.input.ReviewClosed = true
				continue
			}
			round := queueAddRound(&in.input, queueAddRoundFlags[flag])
			round.Closed = true
			in.input.Rounds[queueAddRoundFlags[flag]] = *round
			continue
		}
		if flag == "--first" || flag == "--last" {
			if assigned || in.input.Position != "" {
				return call, false
			}
			in.input.Position = strings.TrimPrefix(flag, "--")
			continue
		}
		if !assigned {
			i++
			if i >= len(args) {
				return call, false
			}
			value = args[i]
		}
		if flag == "--reason" {
			in.input.Reason = value
			continue
		}
		if flag == "--key" {
			in.key = value
			continue
		}
		if flag == "--order" {
			for _, part := range strings.Split(value, ",") {
				n, ok := parseNumber(part)
				if !ok {
					return call, false
				}
				in.input.Order = append(in.input.Order, n)
			}
			continue
		}
		if channel := queueAddRoundFlags[flag]; channel != "" {
			n, err := strconv.ParseInt(value, 10, 64)
			if err != nil || n < 0 || strconv.FormatInt(n, 10) != value {
				return call, false
			}
			round := queueAddRound(&in.input, channel)
			switch strings.TrimPrefix(flag, "--"+channel+"-") {
			case "min":
				round.Minimum = &n
			case "max":
				round.Maximum = &n
			case "taper":
				round.Taper = &n
			}
			in.input.Rounds[channel] = *round
			continue
		}
		n, ok := parseNumber(value)
		if !ok {
			return call, false
		}
		switch flag {
		case "--before":
			in.input.Before = &n
		case "--after":
			in.input.After = &n
		case "--expect-config":
			in.input.ExpectedConfigurationRevision = n
		}
	}
	if !client.ValidMutationKey(in.key) || client.ValidateReviewQueueChange(in.action, in.input) != nil {
		return call, false
	}
	call.reviewQueueChange = in
	return call, true
}

// Queue-add round flags map to their channel; --review-closed closes both.
var queueAddRoundFlags = map[string]string{"--review-closed": "all", "--hosted-closed": "hosted", "--cli-closed": "cli", "--hosted-min": "hosted", "--hosted-max": "hosted", "--hosted-taper": "hosted", "--cli-min": "cli", "--cli-max": "cli", "--cli-taper": "cli"}

func queueAddRound(input *client.ReviewQueueChange, channel string) *client.ReviewQueueAddRound {
	if input.Rounds == nil {
		input.Rounds = map[string]client.ReviewQueueAddRound{}
	}
	round := input.Rounds[channel]
	return &round
}

func executeReviewQueueChange(ctx, parent context.Context, c *client.Client, in *reviewQueueChangeInvocation, stdout, stderr io.Writer) int {
	out, err := c.ChangeReviewQueue(ctx, in.action, in.key, in.input)
	if err != nil {
		return reportClientError(stderr, err, parent)
	}
	body, err := json.Marshal(out)
	if err == nil {
		body = append(body, '\n')
		var n int
		n, err = stdout.Write(body)
		if err == nil && n != len(body) {
			err = io.ErrShortWrite
		}
	}
	if err != nil {
		return reportDetails(stderr, ExitConfig, diagnostic{Code: "output_failed", Message: "The queue-change receipt could not be written.", Action: "Retry the exact same queue action, arguments, key and binding; do not invent a replacement key.", OutcomeUnknown: true})
	}
	return ExitSuccess
}
