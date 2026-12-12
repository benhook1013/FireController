package cli

import (
	"strconv"
	"strings"

	"github.com/FireController-FireDevOps/FireController/internal/client"
)

// parseReviewDeferred reads `reviews deferred [--pr N] [--limit N] [--cursor C]`.
func parseReviewDeferred(args []string) (client.ReviewDeferredOptions, bool) {
	var out client.ReviewDeferredOptions
	seen := make(map[string]bool)
	for i := 0; i < len(args); i++ {
		flag, value, assigned := strings.Cut(args[i], "=")
		if seen[flag] || flag != "--pr" && flag != "--limit" && flag != "--cursor" {
			return out, false
		}
		seen[flag] = true
		if !assigned {
			i++
			if i >= len(args) || strings.HasPrefix(args[i], "-") {
				return out, false
			}
			value = args[i]
		}
		switch flag {
		case "--pr":
			n, err := strconv.ParseInt(value, 10, 64)
			if err != nil || n < 1 {
				return out, false
			}
			out.PullNumber = n
		case "--limit":
			n, err := strconv.Atoi(value)
			if err != nil || n < 1 || n > 100 {
				return out, false
			}
			out.Limit = n
		case "--cursor":
			if value == "" {
				return out, false
			}
			out.Cursor = value
		}
	}
	return out, client.ValidateReviewDeferredOptions(out) == nil
}
