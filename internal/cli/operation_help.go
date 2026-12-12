package cli

import "strings"

type operationHelpResponse struct {
	Usage         string            `json:"usage"`
	Required      []string          `json:"required"`
	Optional      []string          `json:"optional"`
	Semantics     []string          `json:"semantics"`
	Example       string            `json:"example"`
	FileExample   map[string]any    `json:"file_example,omitempty"`
	FileFields    map[string]string `json:"file_fields,omitempty"`
	Next          string            `json:"next,omitempty"`
	Documentation string            `json:"documentation"`
}

func validHelpOptions(o options) bool {
	return (!o.hasProfile || validSetupText(o.profile)) && (!o.hasProfilesFile || validSetupText(o.profilesFile))
}

func argumentHelpAction(call invocation) string {
	operation := call.command + " " + call.subcommand
	if call.command == "reviews" && (call.subcommand == "evidence" || call.subcommand == "adjudication" || call.subcommand == "assess") && len(call.position) == 1 && !reviewID(call.position[0], "review_evidence_") {
		return "EVIDENCE_ID must be review_evidence_ followed by exactly 32 lowercase hexadecimal characters. Use the evidence ID returned by the original operation; run " + operation + " --help for details."
	}
	if _, ok := operationHelp(operation); ok {
		return "Run the bound launcher with " + operation + " --help for required fields and examples."
	}
	if call.command == "reviews" || strings.HasPrefix(call.helpOperation, "reviews ") {
		return "Run the bound launcher with reviews --help for supported review commands; reviews rounds --help lists per-PR limits, taper and closure."
	}
	return "Run the bound launcher with help to discover supported commands and matching-release documentation."
}

// This selected local reference supplements the real parsers. Only the exact
// operation-help grammar reaches it, before any profile, file or service work.
func operationHelp(operation string) (operationHelpResponse, bool) {
	if help, ok := reviewFollowingHelp(operation); ok {
		return help, true
	}
	if help, ok := ownerManagementHelp(operation); ok {
		return help, true
	}
	if help, ok := lifecycleHelp(operation); ok {
		return help, true
	}
	guard := "Use the current resource --expect-revision. Omitted fields stay unchanged; at least one edit is required."
	recovery := "Use an explicit --key (1-128 printable ASCII bytes without surrounding whitespace). After uncertain output retry the same key, exact request and binding; never invent a replacement key."
	evidenceID := "EVIDENCE_ID (review_evidence_ followed by exactly 32 lowercase hexadecimal characters)"
	out := operationHelpResponse{Required: []string{}, Optional: []string{}}
	switch operation {
	case "workers help":
		out.Usage = "<bound launcher> workers help"
		out.Optional = []string{"workers create --help", "workers spawn --help", "workers retirement --help", "workers retire --help", "workers restore --help", "workers wake-claim --help", "workers wake-clear --help", "workers list --help", "workers pause-state --help", "workers pause --help", "workers resume --help", "workers pause-history --help", "workers role --help", "workers role-set --help"}
		out.Semantics = []string{"Worker discovery stays in the bound project. Pause reads and changes target the bound worker, independently of job status, primary focus and review execution.", "All help is local; no profile, credential or network reads."}
		out.Example = "<bound launcher> workers list --help"
		out.Documentation = "docs/worker-pause.md"
	case "workers list":
		out.Usage = "<bound launcher> workers list [--limit N] [--cursor CURSOR] [--include-retired]"
		out.Optional = []string{"--limit N (1-100, default 20)", "--cursor CURSOR", "--include-retired (include active and retired workers)"}
		out.Semantics = []string{"Returns one compact active-worker page in the bound project by default; --include-retired includes active and retired workers. Names do not select an authenticated identity or change the current binding.", "Check has_more and continue with the returned cursor. No automatic pagination, pause/history fanout, provider work or writes."}
		out.Example = "<bound launcher> workers list --limit 20"
		out.Documentation = "docs/development.md"
	case "workers role":
		out.Usage = "<bound launcher> workers role"
		out.Semantics = []string{"Reads the worker's role brief: who it is and how it works, with its revision (0 when none is set). Doctor shows the bound worker's brief too."}
		out.Example = "<bound launcher> workers role --worker WORKER_ID"
		out.Documentation = "docs/worker-role.md"
	case "workers role-set":
		out.Usage = "<bound launcher> workers role-set --expect-revision N (--body TEXT | --body-file PATH) --key KEY"
		out.Required = []string{"--expect-revision N (current role brief revision, including 0)", "--body TEXT or --body-file PATH (owner-private UTF-8 file, at most 8 KiB)", "--key KEY"}
		out.Semantics = []string{"Project writer: replaces the whole role brief. Read workers role for the current revision; record standing instructions there, merged tidily rather than appended.", recovery}
		out.Example = "<bound launcher> workers role-set --worker WORKER_ID --expect-revision 0 --body-file /private/role.md --key role-1"
		out.Documentation = "docs/worker-role.md"
	case "workers pause-state":
		out.Usage = "<bound launcher> workers pause-state"
		out.Semantics = []string{"Reads the bound worker's current worker_id, revision, paused flag and private reason. Initially revision 0, paused false and empty reason.", "Coordination pause does not stop a chat, deny writes or change jobs, primary focus or review execution. No history, provider work or writes."}
		out.Example = "<bound launcher> workers pause-state"
		out.Documentation = "docs/worker-pause.md"
	case "workers pause", "workers resume":
		out.Usage = "<bound launcher> " + operation + " --expect-revision N --key KEY"
		out.Required = []string{"--expect-revision N (current worker-pause revision, including 0)", "--key KEY"}
		out.Semantics = []string{"Read workers pause-state for the current revision. Targets only the bound worker; the pause revision is independent of job and primary-focus revisions.", "Changes coordination state only; does not start/stop a chat, deny mutations, edit jobs or change review execution. Same-state no-op preserves its revision.", recovery}
		out.Example = "<bound launcher> workers resume --expect-revision 2 --key resume-1"
		if operation == "workers pause" {
			out.Usage += " --reason TEXT"
			out.Required = append(out.Required, "--reason TEXT (explicit, including empty; at most 1024 UTF-8 bytes)")
			out.Semantics = append(out.Semantics, "The reason stays private; new assignments, progress changes and reconnects preserve the pause. Resume explicitly with workers resume.")
			out.Example = "<bound launcher> workers pause --expect-revision 0 --key pause-1 --reason 'Awaiting human direction'"
		} else {
			out.Semantics = append(out.Semantics, "Explicitly clears both paused and reason. No --reason flag.")
		}
		out.Documentation = "docs/worker-pause.md"
	case "workers pause-history", "jobs primary-history":
		out.Usage = "<bound launcher> " + operation + " [--limit N] [--cursor CURSOR]"
		out.Optional = []string{"--limit N (1-100, default 20)", "--cursor CURSOR"}
		out.Semantics = []string{"Reads one newest-revision-first history page for the bound worker. Check has_more and continue with the returned cursor. No automatic pagination, full job briefs, provider work or writes."}
		out.Example = "<bound launcher> " + operation + " --limit 20"
		out.Documentation = "docs/worker-pause.md"
		if operation == "jobs primary-history" {
			out.Documentation = "docs/worker-focus.md"
		}
	case "jobs primary":
		out.Usage = "<bound launcher> jobs primary"
		out.Semantics = []string{"Reads the bound worker's optional resume focus: worker_id, independent focus revision and job_id. No focus initially means revision 0 and an empty job_id.", "Focus does not limit concurrent jobs. Blocked, parked and completed jobs can remain primary; read jobs read JOB_ID for full context, or jobs assigned for other open assignments. No automatic job/history reads, provider work or writes."}
		out.Example = "<bound launcher> jobs primary"
		out.Documentation = "docs/worker-focus.md"
	case "jobs primary-set", "jobs primary-clear":
		out.Usage = "<bound launcher> " + operation + " --expect-revision N --key KEY"
		out.Required = []string{"--expect-revision N (current primary-focus revision, including 0)", "--key KEY"}
		out.Semantics = []string{"Read jobs primary for the focus revision; do not use the job revision. Targets the bound worker and preserves job status, brief, assignment and other active jobs.", "An unchanged selection preserves the focus revision. Reassigning or unassigning a selected job clears its previous worker's focus automatically.", recovery}
		out.Example = "<bound launcher> jobs primary-clear --expect-revision 2 --key focus-clear-1"
		if operation == "jobs primary-set" {
			out.Usage = "<bound launcher> jobs primary-set JOB_ID --expect-revision N --key KEY"
			out.Required = append([]string{"JOB_ID (currently assigned to the bound worker in this project)"}, out.Required...)
			out.Example = "<bound launcher> jobs primary-set job_0123456789abcdef0123456789abcdef --expect-revision 0 --key focus-1"
		}
		out.Documentation = "docs/worker-focus.md"
	case "jobs help":
		out.Usage = "<bound launcher> jobs help"
		out.Optional = []string{"jobs create --help", "jobs primary --help", "jobs primary-set --help", "jobs primary-clear --help", "jobs primary-history --help", "jobs assigned", "jobs read JOB_ID", "jobs status JOB_ID", "jobs revision JOB_ID REVISION", "jobs history --help", "jobs progress-history --help", "jobs update --help", "jobs checklist-item --help"}
		out.Semantics = []string{"Use jobs read for the full current standing brief and progress; jobs status and assigned are selection aids.", "jobs history contains private state snapshots including historical briefs; progress-history contains only archived progress. Each archive read is one bounded page with explicit continuation."}
		out.Example = "<bound launcher> jobs history --help"
		out.Documentation = "docs/development.md"
	case "jobs history", "jobs progress-history":
		out.Usage = "<bound launcher> " + operation + " JOB_ID [--limit N] [--cursor CURSOR]"
		out.Required = []string{"JOB_ID"}
		out.Optional = []string{"--limit N (1-100, default 20)", "--cursor CURSOR"}
		out.Semantics = []string{"One private archive page. Check has_more and use only the returned cursor for deliberate continuation; byte budgets may shorten the page. No automatic pagination, provider work or writes."}
		if operation == "jobs history" {
			out.Semantics = append(out.Semantics, "Oldest revision first. Each item's state includes its historical standing brief and job fields. For a known revision use jobs revision JOB_ID REVISION directly, without paging. This archive does not recreate unimported source history.", "Save larger pages privately and extract only the needed revision locally rather than passing all historical briefs into model context. Use jobs read JOB_ID for current standing instructions.")
		} else {
			out.Semantics = append(out.Semantics, "Newest progress sequence first. Contains archived progress, not historical standing briefs; use jobs revision JOB_ID REVISION for a known brief revision or jobs history JOB_ID for discovery.")
		}
		out.Example = "<bound launcher> " + operation + " job_0123456789abcdef0123456789abcdef --limit 20"
		out.Documentation = "docs/job-state.md"
	case "reviews help":
		out.Usage = "<bound launcher> reviews help"
		out.Optional = []string{"reviews following --help", "reviews follow --help", "reviews unfollow --help", "reviews policy --help", "reviews policy-configure --help", "reviews execution-configure --help", "reviews attempt-settle --help", "reviews hosted-recover --help", "reviews hosted-release --help", "reviews hosted-unread --help", "reviews settle-hosted --help", "reviews queue-add --help", "reviews queue-move --help", "reviews queue-remove --help", "reviews execution --help", "reviews subagent-record --help", "reviews subagent-read --help", "reviews subagent-update --help", "reviews queue --help", "reviews rounds --help", "reviews evidence --help", "reviews adjudication --help", "reviews route-create --help", "reviews route --help", "reviews routes --help", "reviews route-decide --help", "reviews route-fix --help", "reviews assess --help", "reviews source-assess --help", "reviews ci-assess --help", "reviews ci-wait --help", "reviews actions-liveness --help", "reviews actions-run --help", "reviews activity --help", "reviews deferred --help", "reviews scheduling --help", "reviews readiness --help", "reviews operations --help", "reviews watch --help", "reviews operation-control --help", "reviews runs --help", "reviews run --help", "reviews decide --help", "reviews fix --help", "reviews operational-fix --help", "reviews decide-batch --help", "reviews fix-batch --help", "reviews finalize --help", "reviews publish --help", "reviews publication --help", "reviews publication-recover --help", "reviews source-operation --help", "reviews request --help", "reviews start --help", "reviews run-read --help", "reviews operation --help", "reviews source-refresh --help"}
		out.Optional = append(out.Optional, "reviews queue-restore --help", "reviews queue-reorder --help", "reviews queue-priority --help", "reviews correct-fix --help")
		out.Semantics = []string{"queue, rounds read and assessments read retained state. Read findings with reviews evidence EVIDENCE_ID and decisions/revision with reviews adjudication EVIDENCE_ID.", "Project writers use queue-restore for deliberate retired-PR reactivation and queue-reorder for relative ordering of selected enrolled PRs; both require the current configuration revision and explicit key and do no provider work.", "source-refresh explicitly reads GitHub; request submits review work. finalize records adjudication and automatically queues its GitHub summary; publish repairs historical delivery. decide/fix and their batches change local evidence. Round grants, closure and taper updates only change local settings.", "Help is local; no profile, credential or service reads. Documentation paths refer to the same installed release."}
		out.Example = "<bound launcher> reviews decide --help"
		out.Documentation = "docs/review-controls.md"
		out.Next = "docs/review-publication.md describes GitHub checkpoint publication; docs/review-execution.md describes review requests and retained operations."
	case "reviews subagent-record":
		out.Usage = "<bound launcher> reviews subagent-record --file PRIVATE_JSON --key KEY"
		out.Required = []string{"--file PRIVATE_JSON", "--key KEY"}
		out.Semantics = []string{"Records one actual completed subagent review through the bound worker; no administrator import, provider request or CodeRabbit credit.", "Use a private regular UTF-8 JSON file within256KiB with pull_number, full reviewed head_sha, reviewer, scope, duration_seconds and findings. No clock times: the service stamps the finish on receipt; optional finished_ago_seconds files a round late. Counts and identities are derived. Optional finalized:true requires all decisions, including a valid zero-finding review.", "reviewer and scope: nonblank, at most 128 UTF-8 bytes each. coverage_limits: optional array of at most 16 nonblank strings, each at most 1024 UTF-8 bytes; put long limitations there. findings: array of at most 100 entries; title at most 500 bytes, detail at most 16 KiB, decision reason at most 2048 bytes. See matching docs for enums and update fields.", recovery}
		out.Example = "<bound launcher> reviews subagent-record --file /private/review.json --key subagent-1"
		out.Documentation = "docs/subagent-reviews.md"
	case "reviews subagent-read":
		out.Usage = "<bound launcher> reviews subagent-read RUN_ID"
		out.Required = []string{"RUN_ID (review_run_ followed by32 lowercase hexadecimal characters)"}
		out.Semantics = []string{"Reads one worker-recorded subagent review, its current findings and stable per-run revision without provider work or writes.", "Use the returned revision for guarded changes. Finding indexes are zero-based immutable array order. Does not claim CodeRabbit coverage or merge readiness."}
		out.Example = "<bound launcher> reviews subagent-read review_run_0123456789abcdef0123456789abcdef"
		out.Documentation = "docs/subagent-reviews.md"
	case "reviews subagent-update":
		out.Usage = "<bound launcher> reviews subagent-update RUN_ID --file PRIVATE_JSON --key KEY"
		out.Required = []string{"RUN_ID", "--file PRIVATE_JSON", "--key KEY"}
		out.Semantics = []string{"Use a private regular UTF-8 JSON file within256KiB with current expected_revision and decisions, fixes or finalize:true. Omitted findings stay unchanged; the selected changes commit atomically.", "Each decision has finding, accepted/rejected/deferred disposition and its own reason. Each fix has finding, required expected_sha (empty when absent), full fix_sha and proof_note. Finalization freezes counts and requires every finding decided; later corrections retain captured text and frozen counts.", "Optional retime {finished_ago_seconds, duration_seconds, reason} corrects the round's times relative to now; the change is audited with the acting worker and reason.", recovery}
		out.Example = "<bound launcher> reviews subagent-update review_run_0123456789abcdef0123456789abcdef --file /private/changes.json --key subagent-fix-1"
		out.Documentation = "docs/subagent-reviews.md"
	case "reviews rounds":
		out.Usage = "<bound launcher> reviews rounds read --pr NUMBER --channel cli|hosted"
		out.Optional = []string{"reviews rounds read --help", "reviews rounds grant --help", "reviews rounds close --help", "reviews rounds taper --help"}
		out.Semantics = []string{"read returns current local per-PR/channel minimum, maximum, used, dry streak, taper, closure and revision without provider work.", "grant sets finite additional bounds or reopens the selected channel; close stops new dispatch. Both require project write authority, the current --expect-revision and an explicit --key. Help performs no action."}
		out.Example = "<bound launcher> reviews rounds read --pr 42 --channel hosted"
		out.Documentation = "docs/review-round-controls.md"
	case "reviews rounds grant":
		out.Usage = "<bound launcher> reviews rounds grant --pr NUMBER --channel cli|hosted --expect-revision N --max N [--min N] --key KEY | --exact N instead of --min/--max"
		out.Required = []string{"--pr NUMBER (canonical positive PR number, 1-2147483647)", "--channel cli|hosted", "--expect-revision N (current round-control revision, initially 0)", "--max N (1-1000 more rounds allowed, beyond rounds already completed or pending; not a lifetime total), or --exact N", "--key KEY"}
		out.Optional = []string{"--expected-revision N (compatible alias for --expect-revision; do not combine revision flags)", "--min N (0 to --max more rounds required, beyond rounds already completed or pending; default 0, which requires nothing more)", "--exact N (1-1000; sets equal minimum/maximum; exclusive with --min and --max)"}
		out.Semantics = []string{"Project writers can grant or reopen this PR/channel directly. Read reviews rounds read first for its current revision; use --expect-revision.", "--min/--max count beyond rounds already taken, never from zero: with 19 completed and 1 pending, --max 13 makes the lifetime cap 33. The receipt echoes completed, pending, minimum_total and maximum_total. A grant replaces the previous limits, so it also lowers them: --max 1 with no completed rounds caps the channel at one round.", "More always means beyond the current round: queued, running and complete-unfinalized work already holds its round, so one more is a further review after it. A round decided and awaiting fixes is already completed.", "Preserves earned dry streak, completed counts and history. Every grant reopens this channel, including after taper. The next eligible completion evaluates taper again; the requested minimum and maximum stay unchanged. Other channels are unchanged. This changes local settings without provider dispatch or a new review.", recovery}
		out.Example = "<bound launcher> reviews rounds grant --pr 42 --channel hosted --expect-revision 1 --min 2 --max 3 --key hosted-42-grant"
		out.Documentation = "docs/review-round-controls.md"
	case "reviews rounds taper":
		out.Optional = []string{"--expected-revision N (compatible alias for --expect-revision; do not combine revision flags)"}
		out.Usage = "<bound launcher> reviews rounds taper --pr NUMBER --channel cli|hosted --expect-revision N --taper N --key KEY"
		out.Required = []string{"--pr NUMBER", "--channel cli|hosted", "--expect-revision N (current configured round-control revision)", "--taper N (1-1000 consecutive eligible rounds with zero accepted findings)", "--key KEY"}
		out.Semantics = []string{"Changes only this configured PR/channel's taper threshold. Preserves minimum, maximum, earned dry streak, completed counts, epoch and explicit closure; grants no extra rounds and does not reopen a closed channel.", "Reassesses taper against retained progress and the original grant boundary. No provider dispatch or new review. Omit --min, --max and --exact.", recovery}
		out.Example = "<bound launcher> reviews rounds taper --pr 42 --channel hosted --expect-revision 2 --taper 2 --key hosted-42-taper"
		out.Documentation = "docs/review-round-controls.md"
	case "reviews rounds close":
		out.Optional = []string{"--expected-revision N (compatible alias for --expect-revision; do not combine revision flags)"}
		out.Usage = "<bound launcher> reviews rounds close --pr NUMBER --channel cli|hosted --expect-revision N --key KEY"
		out.Required = []string{"--pr NUMBER (canonical positive PR number, 1-2147483647)", "--channel cli|hosted", "--expect-revision N (current round-control revision)", "--key KEY"}
		out.Semantics = []string{"Project writers can close this PR/channel directly. Read reviews rounds read for the current --expect-revision. No --min, --max or --exact is accepted.", "Stops new dispatch, including queued/prepared work at its final guard. Does not cancel a possibly posted action: its result can still be captured, adjudicated and counted once.", "Preserves earned dry streak, completed counts and history; other channels are unchanged. A later explicit grant reopens this channel. This local mutation performs no provider dispatch.", recovery}
		out.Example = "<bound launcher> reviews rounds close --pr 42 --channel cli --expect-revision 2 --key cli-42-close"
		out.Documentation = "docs/review-round-controls.md"
	case "reviews rounds read":
		out.Usage = "<bound launcher> reviews rounds read --pr NUMBER --channel cli|hosted"
		out.Required = []string{"--pr NUMBER (canonical positive PR number, 1-2147483647)", "--channel cli|hosted"}
		out.Semantics = []string{"Reads current local settings and credited completion counters for one PR/channel without provider work or writes. configured:false and revision zero explicitly mean no retained grant.", "Returns state first: open, rounds_used_up, clean_streak_met, closed or not_configured, with state_detail in the web UI's words. Only open allows another review; read state rather than combining closed with the counters. Also returns minimum, maximum, used, dry, taper, tapered, closed and revision, separate from historical run totals.", "For a finite maximum, maximum minus used is remaining completed-round capacity before in-flight work. maximum_unbounded:true has no finite remainder. Taper, closure, pending finalization and other admission requirements can still prevent another start; this read grants no permission."}
		out.Example = "<bound launcher> reviews rounds read --pr 42 --channel cli"
		out.Documentation = "docs/review-round-controls.md"
	case "reviews queue":
		out.Usage = "<bound launcher> reviews queue [--active] [--limit N] [--cursor CURSOR]"
		out.Optional = []string{"--active (open, nonretired PRs only, filtered before pagination; compact scalar summaries)", "--limit N (1-100, default 5)", "--cursor CURSOR (continue the returned retained-snapshot page with the same view)"}
		out.Semantics = []string{"Reads one ordered retained queue page without provider work or automatic pagination. Default output preserves merged/closed history and its full queue detail; --active selects only open, nonretired entries before applying the page limit.", "--active returns scalar PR summaries rather than nested round-control history. The default 5 is the retained page size, not channel-front selection. Continue has_more with the returned cursor and same view.", "Optional review_size supplies configured sizing preferences, observed file count, headroom and historical completed-review context. Suggested maximum warnings never require acknowledgement or block review. Accepts no positional PR number or --snapshot flag. Queue entries alone do not establish review coverage, current CI or merge readiness."}
		out.Example = "<bound launcher> reviews queue --active --limit 20"
		out.Documentation = "docs/review-workspace.md"
	case "reviews evidence", "reviews adjudication":
		out.Usage = "<bound launcher> " + operation + " EVIDENCE_ID"
		out.Required = []string{evidenceID}
		out.Semantics = []string{"Reads retained data for one native evidence ID in the bound project without provider work, new reviews, writes or automatic finalization. Use the evidence ID returned by its original operation; a run, refresh or attempt ID is a different identity."}
		if operation == "reviews evidence" {
			out.Semantics = append(out.Semantics, "Returns the original captured comparison, completeness, outcome and finding text/indexes. Capture completion does not mean its findings are accepted, fixed or finalized; read reviews adjudication EVIDENCE_ID for current decisions and revision.")
		} else {
			out.Semantics = append(out.Semantics, "Returns the current adjudication revision, dispositions, reasons, fix proof, finalized flag and any frozen original counts. Read reviews evidence EVIDENCE_ID for original finding text; use this returned revision for guarded decision, fix or finalization edits.")
		}
		out.Example = "<bound launcher> " + operation + " review_evidence_0123456789abcdef0123456789abcdef"
		out.Documentation = "docs/review-controls.md"
	case "reviews route-create":
		out.Usage = "<bound launcher> reviews route-create EVIDENCE_ID --finding INDEX (--target-pr NUMBER | --unassigned) --expect-revision N --reason TEXT --key KEY [--expect-route-revision N]"
		out.Required = []string{evidenceID, "--finding INDEX (zero-based, 0-99)", "--target-pr NUMBER (different enrolled PR in the same project and repository) or --unassigned (explicit unresolved work)", "--expect-revision N (current source adjudication revision, initially 0)", "--reason TEXT (nonblank, up to 2048 UTF-8 bytes)", "--key KEY"}
		out.Optional = []string{"--expect-route-revision N (current receiving-route revision when rerouting; omitted means 0 for an initial route)"}
		out.Semantics = []string{"Read reviews evidence EVIDENCE_ID and reviews adjudication EVIDENCE_ID for the original finding and current source revision. Routes target an actual different enrolled PR or explicit --unassigned, never a worker or job. A job/note/message handoff alone does not settle the source finding.", "Creates a route and changes the source disposition to routed. Returns the new route id/revision and source_revision; use the updated source revision for subsequent source edits. Unassigned work remains unresolved and trackable but does not block further source reviews. This is not fix proof or merge approval; merging still requires manual approval.", "Rerouting requires the existing route revision and preserves superseded history. Original evidence and finalized counts stay unchanged; a route with fix proof cannot be silently superseded. No provider work, review request, implicit message or owner acceptance.", recovery}
		out.Example = "<bound launcher> reviews route-create review_evidence_0123456789abcdef0123456789abcdef --finding 0 --target-pr 84 --expect-revision 2 --reason 'Owned by the receiving PR' --key route-create-1"
		out.Documentation = "docs/review-routes.md"
	case "reviews route":
		out.Usage = "<bound launcher> reviews route ROUTE_ID"
		out.Required = []string{"ROUTE_ID (review_route_ followed by exactly 32 lowercase hexadecimal characters)"}
		out.Semantics = []string{"Reads one same-project route, receiving revision/disposition/fix proof and original source anchor/finding text. Explicit reads retain superseded history; superseded routes cannot receive new decisions or fixes.", "Provider-free read with no writes, acceptance, source refresh or review request. Use the route revision for route-decide or route-fix; source changes use the separate source adjudication revision."}
		out.Example = "<bound launcher> reviews route review_route_0123456789abcdef0123456789abcdef"
		out.Documentation = "docs/review-routes.md"
	case "reviews routes":
		out.Usage = "<bound launcher> reviews routes --pr NUMBER [--limit N] [--cursor CURSOR]"
		out.Required = []string{"--pr NUMBER (receiving PR, canonical positive number)"}
		out.Optional = []string{"--limit N (1-100, default 5)", "--cursor CURSOR (continue the same receiving PR)"}
		out.Semantics = []string{"Lists active incoming routes for this receiving PR, with compact source identities and receiving state. Full finding text and superseded history require reviews route ROUTE_ID.", "Reads one scoped page with cursor and has_more, without automatic pagination, provider work, writes or new reviews. Accepts no positional PR, --snapshot or worker/job target selector."}
		out.Example = "<bound launcher> reviews routes --pr 84 --limit 5"
		out.Documentation = "docs/review-routes.md"
	case "reviews route-decide":
		out.Usage = "<bound launcher> reviews route-decide ROUTE_ID --expect-revision N --disposition accepted|rejected|deferred --reason TEXT --key KEY"
		out.Required = []string{"ROUTE_ID (review_route_ followed by 32 lowercase hexadecimal characters)", "--expect-revision N (current receiving-route revision, at least 1)", "--disposition accepted|rejected|deferred", "--reason TEXT (nonblank, up to 2048 UTF-8 bytes)", "--key KEY"}
		out.Semantics = []string{"Read reviews route ROUTE_ID first. Records the receiving decision using that route's revision, not the source adjudication revision. Acceptance without fix proof remains pending; rejection records its reason without inventing a fix.", "Preserves original source evidence and frozen counts. Superseded routes and proof-discarding changes are refused. No provider work, source decision rewrite or implicit review request.", recovery}
		out.Example = "<bound launcher> reviews route-decide review_route_0123456789abcdef0123456789abcdef --expect-revision 1 --disposition accepted --reason 'Verified receiving scope' --key route-decision-1"
		out.Documentation = "docs/review-routes.md"
	case "reviews route-fix":
		out.Usage = "<bound launcher> reviews route-fix ROUTE_ID --expect-revision N --expect-sha SHA --fix-sha SHA --proof TEXT --key KEY"
		out.Required = []string{"ROUTE_ID (review_route_ followed by 32 lowercase hexadecimal characters)", "--expect-revision N (current receiving-route revision, at least 1)", "--expect-sha SHA (use --expect-sha= when no fix exists)", "--fix-sha SHA (40 lowercase hexadecimal characters)", "--proof TEXT (nonblank, up to 2048 UTF-8 bytes)", "--key KEY"}
		out.Semantics = []string{"Read reviews route ROUTE_ID for its current receiving revision and fix SHA. Records verified fix proof only for an active accepted route. Empty --expect-sha= asserts no prior fix; correction requires the exact current SHA.", "Preserves original source evidence, attribution and frozen counts while updating the receiving obligation. No provider work, new review, source finalization or allowance change.", recovery}
		out.Example = "<bound launcher> reviews route-fix review_route_0123456789abcdef0123456789abcdef --expect-revision 2 --expect-sha= --fix-sha 0123456789abcdef0123456789abcdef01234567 --proof 'Verified published fix' --key route-fix-1"
		out.Documentation = "docs/review-routes.md"
	case "reviews assess":
		out.Usage = "<bound launcher> reviews assess EVIDENCE_ID"
		out.Required = []string{evidenceID}
		out.Semantics = []string{"Applies current project policy and local finding obligations to the PR identified by native evidence; its original captured comparison is retained.", "sufficient describes completed PR/channel review progress, preserved across later Git changes. It does not verify current GitHub source, required CI or unresolved provider threads, or declare merge readiness.", "Reads retained facts without provider work or writes. Use reviews source-assess --pr NUMBER for source policy or reviews readiness --pr NUMBER for the combined retained assessment."}
		out.Example = "<bound launcher> reviews assess review_evidence_0123456789abcdef0123456789abcdef"
		out.Documentation = "docs/review-controls.md"
	case "reviews source-assess":
		out.Usage = "<bound launcher> reviews source-assess --pr NUMBER"
		out.Required = []string{"--pr NUMBER (canonical positive PR number, 1-2147483647)"}
		out.Semantics = []string{"Applies current local review policy, completed PR/channel review progress and finding obligations for the selected PR using its latest retained source identity.", "Source observation and policy evaluation times differ. This result does not establish current GitHub freshness or assess required CI, provider threads or merge-state gates; reviews readiness --pr NUMBER combines those retained components.", "Reads stored facts without provider work or writes. Use reviews source-refresh --help for explicit external collection."}
		out.Example = "<bound launcher> reviews source-assess --pr 42"
		out.Documentation = "docs/review-source.md"
	case "reviews ci-assess":
		out.Usage = "<bound launcher> reviews ci-assess --pr NUMBER [--diagnostics]"
		out.Optional = []string{"--diagnostics (retained required contexts and selected CheckRun/Commit Status identities; no GitHub calls)"}
		out.Required = []string{"--pr NUMBER (canonical positive PR number, 1-2147483647)"}
		out.Semantics = []string{"Assesses retained required CI for the latest stored source comparison and current local repository, configuration and capability binding.", "Reports satisfied, failed, pending, unproven or not required. not_required means the selected base branch has no required checks; optional workflows may still be running or failing and are not assessed here. Review-channel policy, findings and provider thread/merge-state gates remain separate; reviews readiness --pr NUMBER combines the retained assessments.", "Reads stored facts without provider work or writes; requires a completed source refresh with CI (--ci) or readiness. For current CI checking, reviews ci-wait returns required-check details using the final merge branch gate without a separate source refresh; use reviews ci-wait --help. Use reviews source-refresh --help when a retained selected-base assessment is intended."}
		out.Example = "<bound launcher> reviews ci-assess --pr 42"
		out.Documentation = "docs/review-ci.md"
	case "reviews readiness":
		out.Usage = "<bound launcher> reviews readiness --pr NUMBER"
		out.Required = []string{"--pr NUMBER (canonical positive PR number, 1-2147483647)"}
		out.Semantics = []string{"Combines current local policy, finalized PR/channel review progress, finding/route obligations, retained required CI, thread resolution and provider merge-state facts for the latest stored comparison.", "Required CI describes the selected base branch, not all workflow health. not_required does not mean workflows passed or stopped; GitHub merge-state gates remain separate. ready_as_observed describes the retained observation times. Missing, changed or conflicting input bindings remain held; it does not authorize a merge or guarantee GitHub remains unchanged.", "Reads stored facts without provider work or writes. Use reviews source-refresh --help to explicitly collect readiness with --readiness."}
		out.Example = "<bound launcher> reviews readiness --pr 42"
		out.Documentation = "docs/review-readiness.md"
	case "reviews runs":
		out.Usage = "<bound launcher> reviews runs NUMBER [--snapshot SNAPSHOT_ID] [--limit N] [--cursor CURSOR]"
		out.Required = []string{"NUMBER (canonical positive PR number)"}
		out.Optional = []string{"--snapshot SNAPSHOT_ID (retained snapshot; omission reads the current stored workspace)", "--limit N (1-100, default 5)", "--cursor CURSOR (continue the same scoped snapshot)"}
		out.Semantics = []string{"Reads one newest-first stored run-summary page without full findings, automatic pagination, provider refresh or new review.", "CLI/MCP omit unrelated workspace-origin source, observed_at and recorded_at fields; the API retains them. Each item's started_at/finished_at describes that review's capture window, and item source identifies its original producer. Snapshot identity, revision and continuation remain intact.", "Use reviews run RUN_ID for full retained findings and original native operation/evidence anchors for execution status and applicability. Run timestamps alone do not establish current GitHub freshness or coverage."}
		out.Example = "<bound launcher> reviews runs 42 --limit 5"
		out.Documentation = "docs/review-workspace.md"
	case "reviews run":
		out.Usage = "<bound launcher> reviews run RUN_ID [--snapshot SNAPSHOT_ID]"
		out.Required = []string{"RUN_ID (the review_run_ ID returned by reviews runs)"}
		out.Optional = []string{"--snapshot SNAPSHOT_ID (use the snapshot returned by reviews runs to read that retained version)"}
		out.Semantics = []string{"Reads the stored review and its full retained findings. Use the run ID from the list response, which differs from an operation, selection, provider run or legacy finding ID.", "Runs and findings must already exist in the selected project and snapshot. This read does not discover or import provider history."}
		out.Example = "<bound launcher> reviews run review_run_0123456789abcdef0123456789abcdef"
		out.Documentation = "docs/review-workspace.md"
	case "reviews decide":
		out.Usage = "<bound launcher> reviews decide EVIDENCE_ID --key KEY --expect-revision N --finding INDEX --disposition accepted|rejected|deferred --reason TEXT [--expect-route-revision N]"
		out.Required = []string{"EVIDENCE_ID", "--key KEY", "--expect-revision N (current adjudication revision, initially 0)", "--finding INDEX (zero-based, 0-99)", "--disposition accepted|rejected|deferred", "--reason TEXT (nonblank, up to 2048 UTF-8 bytes)"}
		out.Optional = []string{"--expect-route-revision N (current route revision when replacing a routed decision)"}
		out.Semantics = []string{"Read reviews evidence EVIDENCE_ID for finding text and reviews adjudication EVIDENCE_ID for current revision and dispositions. Use the returned revision for each subsequent edit.", "accepted means the finding is useful work; rejected records why it is not valid; deferred marks a valid finding not worth fixing now (closed, never blocks the PR, listed by reviews deferred). Create routed findings with reviews route-create, not --disposition routed. An accepted finding with fix proof cannot be silently rejected.", "The last decision on a completed review freezes source counts and queues a GitHub summary. The command does not wait for GitHub. Later corrections preserve the frozen counts.", recovery}
		out.Example = "<bound launcher> reviews decide review_evidence_0123456789abcdef0123456789abcdef --key decision-1 --expect-revision 0 --finding 0 --disposition accepted --reason 'Verified against current source'"
		out.Documentation = "docs/review-controls.md"
	case "reviews finalize":
		out.Usage = "<bound launcher> reviews finalize EVIDENCE_ID --expect-revision N --key KEY"
		out.Required = []string{"EVIDENCE_ID", "--expect-revision N (current adjudication revision)", "--key KEY"}
		out.Semantics = []string{"Complete native reviews finalize automatically once every finding has a decision. Use this command for older eligible results that still need finalization.", "Read reviews adjudication EVIDENCE_ID for the current revision. Calling finalize at the current already-finalized revision returns the existing state.", "Finalization freezes the original counts and queues one GitHub summary. Accepted findings can still await fixes. Finalization does not request a new review.", recovery}
		out.Example = "<bound launcher> reviews finalize review_evidence_0123456789abcdef0123456789abcdef --expect-revision 2 --key finalize-1"
		out.Documentation = "docs/review-controls.md"
	case "reviews settle-hosted":
		out.Usage = "<bound launcher> reviews settle-hosted --pr N --file PATH --key KEY"
		out.Required = []string{"--pr N", "--file PATH (private regular UTF-8 JSON file, at most 2 MiB)", "--key KEY"}
		out.Semantics = []string{"Settle retained CodeRabbit Hosted results started directly on GitHub. Read reviews runs N and reviews run RUN_ID for the stable run ID and each source_finding_id.", "Include 1–10 unique runs and all their findings, up to 100 total. For zero findings supply findings:[]. Use accepted, rejected or deferred with a nonblank reason. Accepted findings require a full 40-character lowercase hexadecimal fix_sha and nonblank proof_note. Omit both fix fields for rejections. Reason and proof are limited to 2048 UTF-8 bytes each.", recovery}
		out.FileFields = map[string]string{"count_round": "Required boolean. True counts this batch as one Hosted round. False settles without round credit.", "runs": "Selected objects with run_id and findings, using source_finding_id as finding_id"}
		out.FileExample = map[string]any{"count_round": false, "runs": []any{map[string]any{"run_id": "review_run_0123456789abcdef0123456789abcdef", "findings": []any{}}}}
		out.Example = "<bound launcher> reviews settle-hosted --pr 42 --file /private/settlement.json --key hosted-settlement-1"
		out.Documentation = "docs/github-observation.md"
	case "reviews decide-batch", "reviews fix-batch":
		out.Usage = "<bound launcher> " + operation + " EVIDENCE_ID --file PATH --key KEY"
		out.Required = []string{"EVIDENCE_ID", "--file PATH (private regular UTF-8 JSON file, at most 2 MiB)", "--key KEY"}
		out.Semantics = []string{"Validates the complete strict file before loading profiles or contacting the service. One expected_revision and 1-100 explicitly selected unique zero-based finding indexes (0-99) are required; unknown, duplicate and null required fields are refused.", "Applies all items atomically, including browser projection, audit/event history and one compact receipt. A bad later item or stale guard rolls back the complete batch. No per-item commits, provider work, automatic retries or implicit finalization.", "Read reviews evidence EVIDENCE_ID for original findings and reviews adjudication EVIDENCE_ID for the current revision, dispositions and fix SHAs. Immutable source and finalized counts are retained.", recovery}
		out.FileFields = map[string]string{"expected_revision": "Current adjudication revision, initially 0", "items": "1-100 explicit unique finding objects; unselected findings stay unchanged"}
		if operation == "reviews decide-batch" {
			out.FileExample = map[string]any{"expected_revision": 0, "items": []any{map[string]any{"finding": 0, "disposition": "accepted", "reason": "Verified against source and focused proof"}}}
			out.Semantics = append(out.Semantics, "Each item requires finding, disposition accepted|rejected|deferred and its own nonblank reason (at most 2048 UTF-8 bytes). Optional expected_route_revision guards a routed source correction; receiving fix authority remains separate. No accept-all selection or shared default reason.")
		} else {
			out.FileExample = map[string]any{"expected_revision": 1, "items": []any{map[string]any{"finding": 0, "expected_sha": "", "fix_sha": "0123456789abcdef0123456789abcdef01234567", "proof_note": "Verified published fix and focused test"}}}
			out.Semantics = append(out.Semantics, "Each item requires finding, expected_sha (the currently stored fix_sha, or an explicit empty string for the first fix; not the PR head or original reviewed SHA), fix_sha (40 lowercase hexadecimal characters) and its own nonblank proof_note (at most 2048 UTF-8 bytes). Only accepted source findings can receive proof; receiving routed fixes use route controls.")
		}
		out.Example = "<bound launcher> " + operation + " review_evidence_0123456789abcdef0123456789abcdef --file /private/selected-findings.json --key selected-batch-1"
		out.Documentation = "docs/review-controls.md"
	case "reviews publish":
		out.Usage = "<bound launcher> reviews publish EVIDENCE_ID --expect-revision N --key KEY [--wait-seconds N]"
		out.Required = []string{"EVIDENCE_ID", "--expect-revision N (current source adjudication revision)", "--key KEY"}
		out.Optional = []string{"--wait-seconds N (0-900, default 2)"}
		out.Semantics = []string{"Explicitly requests a GitHub checkpoint comment for complete finalized native evidence, subject to existing publication authority. Uses original frozen counts and captured head; it does not publish finding bodies or current fix proof.", "A pending receipt is not confirmation. Read reviews publication PUBLICATION_ID to recover stored state without provider work. Publication does not request a review, refresh source or change allowances; finalization already queues delivery, so routine review work needs no reviews publish call.", recovery}
		out.Example = "<bound launcher> reviews publish review_evidence_0123456789abcdef0123456789abcdef --expect-revision 3 --key checkpoint-1 --wait-seconds 0"
		out.Documentation = "docs/review-publication.md"
	case "reviews hosted-unread":
		out.Usage = "<bound launcher> reviews hosted-unread ATTEMPT_ID"
		out.Required = []string{"ATTEMPT_ID (attempt_id of the failed / hosted_finished_incomplete Hosted operation)"}
		out.Semantics = []string{"Shows a finished CodeRabbit review FireController couldn't read: PR, round, head and the provider's raw comments with file and line, verbatim. No provider work.", "Record its findings by hand with reviews subagent-record (reviewer \"CodeRabbit (recorded by hand)\") on that head and adjudicate them, release the hold with reviews hosted-release naming the recorded run, and report health report controller_fault with the operation ID so the parser is fixed. This is the CLI equivalent of MCP review_hosted_unread_read."}
		out.Example = "<bound launcher> reviews hosted-unread review_attempt_0123456789abcdef0123456789abcdef"
		out.Documentation = "docs/review-execution.md"
	case "reviews publication":
		out.Usage = "<bound launcher> reviews publication PUBLICATION_ID"
		out.Required = []string{"PUBLICATION_ID"}
		out.Semantics = []string{"Reads one retained checkpoint publication, including its state, revision and confirmed comment link, without provider work or retrying publication.", "This is the CLI equivalent of MCP review_checkpoint_read. Use reviews publication-recover only when deliberate recovery is needed."}
		out.Example = "<bound launcher> reviews publication review_publication_0123456789abcdef0123456789abcdef"
		out.Documentation = "docs/review-publication.md"
	case "reviews publication-recover":
		out.Usage = "<bound launcher> reviews publication-recover PUBLICATION_ID --expect-revision N --key KEY [--retry-unposted] [--wait-seconds N]"
		out.Required = []string{"PUBLICATION_ID", "--expect-revision N (current publication revision)", "--key KEY"}
		out.Optional = []string{"--retry-unposted (explicitly permit retry after proven nonpublication)", "--wait-seconds N (0-900, default 2)"}
		out.Semantics = []string{"Explicitly recovers the original checkpoint publication under its current revision; recovery may read GitHub. Read reviews publication PUBLICATION_ID first for the retained state and revision.", "Does not request another review or change its allowance. Retain the original publication identity; do not blindly publish another comment.", recovery}
		out.Example = "<bound launcher> reviews publication-recover review_publication_0123456789abcdef0123456789abcdef --expect-revision 2 --key recover-checkpoint-1"
		out.Documentation = "docs/review-publication.md"
	case "reviews queue-add", "reviews queue-move":
		out.Usage = "<bound launcher> " + operation + " PR --expect-config N --key KEY [destination]"
		out.Required = []string{"PR", "--expect-config N (read reviews execution)", "--key KEY"}
		out.Optional = []string{"--before PR | --after PR | --first | --last"}
		if operation == "reviews queue-add" {
			out.Usage = "<bound launcher> reviews queue-add PR --expect-config N --key KEY [destination] [--review-closed] [--hosted-max N [--hosted-min N]] [--hosted-taper N] [--hosted-closed] [--cli-max N [--cli-min N]] [--cli-taper N] [--cli-closed]"
			out.Optional = append(out.Optional, "--review-closed (close every channel for this PR at enqueue; reopen later with reviews rounds grant)", "--hosted-max/--cli-max N with optional --hosted-min/--cli-min N (additional rounds, like reviews rounds grant; min defaults to 0)", "--hosted-taper/--cli-taper N (clean-round streak, 1-1000)", "--hosted-closed / --cli-closed (close one channel)")
		}
		out.Semantics = []string{"Project write access; changes one queue entry without replacing provider, mode, channels or pause settings. Adding without a destination appends; moving requires one destination.", "Updates website enrollment/order in the same transaction. Existing allowances/taper/history stay unchanged; new PR/channel pairs receive product defaults unless queue-add round options are supplied; those apply in the same transaction (grant, then taper, then close). No provider call or review request. A no-op move retains its configuration revision. Enqueue may include review_size with stored file count, independently configured sizing settings, headroom and historical completed-review context. A suggested-size warning never refuses enrollment or needs acknowledgement.", recovery}
		out.Example = "<bound launcher> reviews queue-add 42 --after 41 --expect-config 3 --key queue-add-42 --review-closed"
		if operation == "reviews queue-move" {
			out.Example = "<bound launcher> reviews queue-move 42 --after 41 --expect-config 3 --key queue-move-42"
		}
		out.Documentation = "docs/review-execution.md"
	case "reviews queue-restore":
		out.Usage = "<bound launcher> reviews queue-restore PR [destination] --expect-config N --key KEY"
		out.Required = []string{"PR", "--expect-config N (read reviews execution)", "--key KEY"}
		out.Optional = []string{"--before PR | --after PR | --first | --last"}
		out.Semantics = []string{"Project write access. Restores one explicitly retired PR to scheduling and Delivery in one transaction. Supply at most one destination. Without one, the PR keeps its configured slot if present, otherwise it is appended.", "Preserves retained review history, existing allowances and taper, and unrelated settings. Requires an existing execution configuration. This local write makes no provider call.", recovery}
		out.Example = "<bound launcher> reviews queue-restore 42 --after 41 --expect-config 3 --key queue-restore-42"
		out.Documentation = "docs/review-execution.md"
	case "reviews queue-priority":
		out.Usage = "<bound launcher> reviews queue-priority [--pulls PR[,PR...] --priority true|false --expect-revision N --key KEY]"
		out.Semantics = []string{"Read current priority flags when no arguments are supplied. Project writers can change flags for selected enrolled PRs with the current priority revision and an explicit key.", "In Auto, flagging any member promotes its verified stack, parents first. Manual order and saved queue positions are unchanged. No provider work is requested."}
		out.Documentation = "docs/review-scheduling.md"
	case "reviews queue-reorder":
		out.Usage = "<bound launcher> reviews queue-reorder --order PR,PR[,PR...] --expect-config N --key KEY"
		out.Required = []string{"--order PR,PR[,PR...] (2–100 unique positive 32-bit enrolled PR numbers)", "--expect-config N (read reviews execution)", "--key KEY"}
		out.Semantics = []string{"Project write access; replaces only the slots occupied by selected PRs in their supplied relative order, updating scheduling and Delivery together. Unnamed slots stay unchanged: [1,2,3,4] with --order 3,1 becomes [3,2,1,4]. Accepts no positional PR, destination or reason; all selected PRs must already be enrolled.", "Preserves retained metadata, review history, allowances/taper and all unrelated configuration and scheduling settings. A no-op returns unchanged with the current configuration revision. Requires an existing execution configuration. Local write only: no provider call or review request.", recovery}
		out.Example = "<bound launcher> reviews queue-reorder --order 42,17 --expect-config 3 --key queue-reorder-42-17"
		out.Documentation = "docs/review-execution.md"
	case "reviews queue-remove":
		out.Usage = "<bound launcher> reviews queue-remove PR --reason superseded|defunct --expect-config N --key KEY"
		out.Required = []string{"PR", "--reason superseded|defunct", "--expect-config N (read reviews execution)", "--key KEY"}
		out.Semantics = []string{"Project write access; atomically removes one enrolled defunct or superseded PR from scheduling and the visible queue. All retained history, allowances, taper and unrelated configuration stay unchanged. The final scheduling item may be removed; the project remains configured with an empty queue.", "Ordinary merged PRs remain completed history. An actually absorbed or superseded merged carrier may be deliberately retired only with --reason superseded; all history is preserved. Defunct merged PRs remain refused. A pending operation refuses removal with operation_id; this command never cancels it. No provider work or review request. Accepts no ordering destination.", recovery}
		out.Example = "<bound launcher> reviews queue-remove 42 --reason superseded --expect-config 3 --key remove-42"
		out.Documentation = "docs/review-execution.md"
	case "reviews execution":
		out.Usage = "<bound launcher> reviews execution"
		out.Semantics = []string{"Reads current stored execution configuration together with independently revisioned scheduling, including automatic_hosted, automatic_cli and their shared authorizing worker. Authorizer records permission, not PR or lane ownership; these are separate reads, not one atomic configuration revision. No provider work or writes.", "Use this revision for an explicit source-refresh or review-request guard. A stale guard refuses before queuing work; read current configuration and submit only the intended operation with a new key."}
		out.Documentation = "docs/review-execution.md"
	case "reviews source-operation":
		out.Usage = "<bound launcher> reviews source-operation OPERATION_ID"
		out.Required = []string{"OPERATION_ID"}
		out.Semantics = []string{"Reads one retained source-refresh operation without starting another GitHub refresh or review.", "Use the complete original review_refresh_ ID from reviews source-refresh, including its prefix and 32 lowercase hexadecimal characters. Review-execution operations are read with reviews operation instead."}
		out.Example = "<bound launcher> reviews source-operation review_refresh_0123456789abcdef0123456789abcdef"
		out.Documentation = "docs/review-source.md"
	case "reviews deferred":
		out.Usage = "<bound launcher> reviews deferred [--pr N] [--limit N] [--cursor CURSOR]"
		out.Optional = []string{"--pr N (findings on PR N or deferred on it as a routed receiver)", "--limit 1–100 (default 50)", "--cursor CURSOR (from the previous page)"}
		out.Semantics = []string{"One provider-free read of the project's current deferred findings, newest decision first: valid findings decided as not worth fixing now. Deferred is a closed decision that never blocks a PR. To collect one later, re-decide it (reviews decide or route-decide) as accepted and record its fix; it then leaves this list."}
		out.Documentation = "docs/review-controls.md"
	case "reviews activity":
		out.Usage = "<bound launcher> reviews activity [--hours N | --since TIME --until TIME] [--timezone IANA] [--pr N]"
		out.Optional = []string{"--hours 1–168 (default 24)", "--since/--until RFC3339 timestamps, paired and at most 7 days apart", "--timezone IANA (default UTC)", "--pr N"}
		out.Semantics = []string{"One provider-free project read of completed Hosted/CLI results, elapsed-hour averages, UTC-aligned buckets with local offset labels and separate attempt diagnostics. No enrollment, configuration, review, quota check or history enumeration. Read coverage limits: retained source is not exhaustive provider inventory or native round credit; undated records remain separate."}
		out.Documentation = "docs/review-activity.md"
	case "reviews scheduling":
		out.Usage = "<bound launcher> reviews scheduling [--pr N] | configure --automatic-hosted true|false [--automatic-cli true|false] --expect-revision N --key KEY | pause --pr N --expect-revision N --key KEY [--reason TEXT] | resume --pr N --expect-revision N --key KEY"
		out.Optional = []string{"--pr N (read one PR pause; omission reads project settings and queued paused PRs)", "configure --automatic-hosted true|false (project writer; authorizes future automatic Hosted requests)", "pause|resume --pr N (writer; holds new/undispatched reviews without changing rounds)", "--reason TEXT (optional with pause, at most 256 UTF-8 bytes)"}
		out.Optional = append(out.Optional, "reviews scheduling history --help", "reviews scheduling read --help", "reviews scheduling configure --help", "reviews scheduling pause --help", "reviews scheduling resume --help")
		out.Semantics = []string{"Automation defaults off. Enabling requires this connection's active bound worker and current project write authority; CLI automation is separately opt-in via --automatic-cli; omission preserves its current value. Existing grants and taper remain unchanged.", "Pause can precede any intent. Existing provider review collection continues, and separate operation pauses remain in effect. Read the current revision; mutations require an explicit key and preserve original-key recovery.", "No live provider request is needed to read or change a PR pause. Enabling project automation authorizes later Hosted or CLI selection under all existing comparison, obligation, round and provider guards."}
		out.Documentation = "docs/review-scheduling.md"
	case "reviews scheduling history":
		out.Usage = "<bound launcher> reviews scheduling history --channel cli|hosted [--before N] [--limit N]"
		out.Required = []string{"--channel cli|hosted"}
		out.Optional = []string{"--before N (exclusive sequence cursor)", "--limit N (1–100; default50)"}
		out.Semantics = []string{"Read bounded actual scheduler decision history, not current eligibility. Adjacent identical passes are condensed with first/last times and occurrence count. Seven-day,256-entry per-lane retention; gaps before enablement or after pruning are not evidence of no decisions. No provider calls or mutations."}
		out.Example = "<bound launcher> reviews scheduling history --channel hosted --limit 20"
		out.Documentation = "docs/review-scheduling.md"
	case "reviews scheduling diagnostics":
		out.Usage = "<bound launcher> reviews scheduling diagnostics --channel cli|hosted"
		out.Required = []string{"--channel cli|hosted"}
		out.Semantics = []string{"Read retained source time/completeness and current local evidence/dependency state for every configured PR. locally_ready is not fresh admission or a dispatch promise; its selection says whether automatic scheduling will pick it (automatic), already used this PR state (retained) or is off for the lane (manual). No source/provider refresh, review request or mutation."}
		out.Example = "<bound launcher> reviews scheduling diagnostics --channel cli"
		out.Documentation = "docs/review-lane-diagnostics.md"
	case "reviews scheduling read":
		out.Usage = "<bound launcher> reviews scheduling read [--pr N]"
		out.Optional = []string{"--pr N (read one PR pause; omission reads project settings and queued paused PRs)"}
		out.Semantics = []string{"Returns stored scheduling state and its independent revision. Use the project revision for configure, or the selected PR revision for pause/resume. No provider request or writes."}
		out.Example = "<bound launcher> reviews scheduling read --pr 42"
		out.Documentation = "docs/review-scheduling.md"
	case "reviews scheduling configure":
		out.Usage = "<bound launcher> reviews scheduling configure --automatic-hosted true|false [--automatic-cli true|false] --expect-revision N --key KEY"
		out.Required = []string{"--automatic-hosted true|false", "--expect-revision N (current project scheduling revision, including 0)", "--key KEY"}
		out.Semantics = []string{"Requires project write. Read reviews scheduling for the current project scheduling revision. Enabling authorizes future automatic Hosted or CLI requests through this connection's active bound worker under the existing review guards. Both default off; CLI omission preserves the current value. Automation does not adjudicate findings or increase grants.", recovery}
		out.Optional = []string{"--automatic-cli true|false (separate opt-in; omission preserves the current CLI setting)"}
		out.Example = "<bound launcher> reviews scheduling configure --automatic-hosted true --expect-revision 0 --key automatic-hosted-1"
		out.Documentation = "docs/review-scheduling.md"
	case "reviews scheduling pause", "reviews scheduling resume":
		out.Usage = "<bound launcher> " + operation + " --pr N --expect-revision N --key KEY"
		out.Required = []string{"--pr N", "--expect-revision N (current PR scheduling revision, including 0)", "--key KEY"}
		out.Semantics = []string{"Requires project write access. Read reviews scheduling read --pr N for this PR's scheduling revision. Changes new/undispatched review scheduling in both channels; existing provider collection continues. Does not change rounds, channel closure or separate operation pauses.", recovery}
		if operation == "reviews scheduling pause" {
			out.Usage += " [--reason TEXT]"
			out.Optional = []string{"--reason TEXT (optional, at most 256 UTF-8 bytes)"}
			out.Semantics = append(out.Semantics, "May pause before the first review intent. No live provider request is needed to pause a PR.")
		} else {
			out.Semantics = append(out.Semantics, "Clears the PR pause and its reason. Accepts no --reason flag; does not resume separately paused operations or reopen closed channels.")
		}
		out.Example = "<bound launcher> " + operation + " --pr 42 --expect-revision 0 --key scheduling-42-1"
		out.Documentation = "docs/review-scheduling.md"
	case "reviews actions-run":
		out.Usage = "<bound launcher> reviews actions-run --run N --attempt N [--limit N]"
		out.Required = []string{"--run N (positive exact workflow run ID)", "--attempt N (positive expected current attempt; a changed attempt refuses)"}
		out.Optional = []string{"--limit N (1-20, default 10; byte bound may omit more rows)"}
		out.Semantics = []string{"Explicit read-only drill-down through existing one-shot source admission; at most 10 GETs in 15 seconds. Complete bounded job counts, active/queued rows first and exact run/attempt/head/suite/workflow identity; omitted rows are explicit.", "Non-atomic observed states are not a heartbeat, no-progress/death proof, runner capacity or required-CI verdict. No logs, runner names, automatic retry, recurring scan, cancellation, restart or recovery authority."}
		out.Example = "<bound launcher> reviews actions-run --run 123 --attempt 1"
		out.Documentation = "docs/provider-observations.md"
	case "reviews actions-liveness":
		out.Usage = "<bound launcher> reviews actions-liveness [--age-hours N] [--limit N]"
		out.Optional = []string{"--age-hours N (1-720, default 24)", "--limit N (1-20 oldest aged observations, default 10; byte bound may omit further rows)"}
		out.Semantics = []string{"Explicit read-only provider diagnostic through existing source workers, at most 10 GETs in 15 seconds per scan. No review request, enrollment, idempotency key or automatic retry.", "Scans all five nonterminal status buckets including obsolete heads, returns bounded oldest update-age observations plus scanned/aged/omitted counts. Non-atomic buckets cannot prove absence; age is not death or no-progress. Runner capacity is unknown. No cancellation, restart, required-CI verdict or recovery permission."}
		out.Example = "<bound launcher> reviews actions-liveness --age-hours 24 --limit 10"
		out.Documentation = "docs/provider-observations.md"
	case "reviews ci-wait":
		out.Usage = "<bound launcher> reviews ci-wait PR (or --target PR[:HEAD[:BASE]] [--target ...]) [--after-observation PR:KEY] [--failure-workflow PR:ID] [--wait-seconds N]"
		out.Required = []string{"PR or --target PR[:HEAD[:BASE]] (1-20 distinct PRs; supplied SHAs must be full lowercase hexadecimal)"}
		out.Optional = []string{"--wait-seconds N (0-900, default 300; zero returns available results immediately without waiting)", "--after-observation PR:KEY (optional per target: wait beyond the passed or failed observation_key already seen; requires the same head and an explicit base pin)", "--failure-workflow PR:ID (repeat up to 16 distinct explicit workflow IDs per target for early failed-job attention; required gate rules stay unchanged)"}
		out.Semantics = []string{"Read-only fresh CI for the actual PR comparison and exact source pins, using required contexts from the default merge branch; no enrollment, idempotency key or review request.", "Returns when the first target passes, fails, changes source, closes or has verified no required checks, or the wait expires. The outer state reports the wake condition; all_targets_passed is true only when every target passed. Inspect targets for individual outcomes. Required-check details identify actionable contexts. Omit completed targets unless continuing to observe them with --after-observation. With --after-observation, an unchanged passed or failed verdict stays quiet. Without that baseline, any terminal result returns immediately. Pending checks alone do not wake this terminal wait.", "CI status does not grant merge permission. Cancellation leaves no durable watch or mutation."}
		out.Example = "<bound launcher> reviews ci-wait --target 42:" + strings.Repeat("a", 40) + " --wait-seconds 300"
		out.Documentation = "docs/ci-wait.md"
	case "reviews operational-fix":
		out.Usage = "<bound launcher> reviews operational-fix EVIDENCE_ID --key KEY --expect-revision N --finding INDEX --expect-digest DIGEST --proof TEXT"
		out.Required = []string{"EVIDENCE_ID", "--key KEY", "--expect-revision N", "--finding INDEX (zero-based, 0-99)", "--expect-digest DIGEST (use --expect-digest= for first proof)", "--proof TEXT (nonblank, up to 2048 UTF-8 bytes)"}
		out.Semantics = []string{"Record verified settings-only or other non-code remediation for an accepted finding. Supply its current operational digest to correct proof. Do not include credentials or secret values.", recovery}
		out.Example = "<bound launcher> reviews operational-fix review_evidence_0123456789abcdef0123456789abcdef --key operational-fix-1 --expect-revision 4 --finding 0 --expect-digest= --proof 'Verified obsolete repository credential entries are absent.'"
		out.Documentation = "docs/review-controls.md"
	case "reviews correct-fix":
		out.Usage = "<bound launcher> reviews correct-fix EVIDENCE_ID --finding N --expect-revision N --expect-sha FULL_SHA --reason TEXT --key KEY"
		out.Required = []string{"EVIDENCE_ID", "--finding N (zero-based, 0-99)", "--expect-revision N", "--expect-sha FULL_SHA (current recorded fix, exactly 40 lowercase hexadecimal characters)", "--reason TEXT (nonblank, up to 2048 UTF-8 bytes)", "--key KEY"}
		out.Semantics = []string{"Reject one finalized accepted native finding with commit fix proof. Read reviews adjudication EVIDENCE_ID for the current revision and recorded fix SHA; --expect-sha is not the PR head. Routed findings and operational proof are not eligible.", "Clears the effective fix proof and records the rejection reason while retaining the previous decision and proof in private audit history, immutable evidence and original frozen counts. Returns only an adjudication_corrected receipt. No provider work, new review or authority change.", recovery}
		out.Example = "<bound launcher> reviews correct-fix review_evidence_0123456789abcdef0123456789abcdef --finding 0 --expect-revision 4 --expect-sha 0123456789abcdef0123456789abcdef01234567 --reason 'Verified the original finding was invalid' --key correction-1"
		out.Documentation = "docs/review-controls.md"
	case "reviews fix":
		out.Usage = "<bound launcher> reviews fix EVIDENCE_ID --key KEY --expect-revision N --finding INDEX --expect-sha SHA --fix-sha SHA --proof TEXT"
		out.Required = []string{"EVIDENCE_ID", "--key KEY", "--expect-revision N", "--finding INDEX (zero-based, 0-99)", "--expect-sha SHA (use --expect-sha= when no fix exists)", "--fix-sha SHA (40 lowercase hexadecimal characters)", "--proof TEXT (nonblank, up to 2048 UTF-8 bytes)"}
		out.Semantics = []string{"Read reviews adjudication EVIDENCE_ID for the current revision and finding fix SHA. Record a verified published fix for an accepted finding; use the returned revision for the next edit. Existing source finalization does not prevent fix proof.", "Empty --expect-sha= asserts no fix is recorded; replacing proof requires its exact current SHA. Retains original finding text, disposition, finalized counts and history. No provider work, source refresh, new review or allowance change.", recovery}
		out.Example = "<bound launcher> reviews fix review_evidence_0123456789abcdef0123456789abcdef --key fix-1 --expect-revision 4 --finding 0 --expect-sha= --fix-sha 0123456789abcdef0123456789abcdef01234567 --proof 'Verified published fix and focused test'"
		out.Documentation = "docs/review-controls.md"
	case "reviews watch":
		out.Usage = "<bound launcher> reviews watch [--pr NUMBER] [--channel cli|hosted] [--limit N] [--after EVENT_CURSOR] [--wait-seconds N]"
		out.Optional = []string{"--pr NUMBER", "--channel cli|hosted", "--limit N (1-100, default 20)", "--after EVENT_CURSOR (same PR/channel filters)", "--wait-seconds N (0-900, default 300)"}
		out.Semantics = []string{"Without --after, returns one bounded attention snapshot and its atomic event_cursor immediately. snapshot.cursor is separate pagination; follow further attention pages explicitly using reviews operations.", "With --after, waits quietly for native review requests and lifecycle changes, including terminal held/failed outcomes. Events identify an original operation; read its current detail. Unrelated project events and keepalives stay quiet. No provider call, review request, inbox message, ownership assignment or automatic pagination. Requires a matching service release; background delivery and idle-chat wakeup depend on host.", "Retain the last successful event_cursor and the same PR/channel filters. Cancellation detaches the wait without changing reviews. Known service shutdown can reconnect within the original wait budget; other failures retain the saved cursor. An expired cursor requires a new snapshot and explicit unfinished-work discovery."}
		out.Example = "<bound launcher> reviews watch --channel hosted --after SAVED_EVENT_CURSOR --wait-seconds 300"
		out.Documentation = "docs/review-operations.md"
	case "reviews operations":
		out.Usage = "<bound launcher> reviews operations [--pr NUMBER] [--channel cli|hosted] [--status attention|pending|all | --all] [--limit N] [--cursor CURSOR]"
		out.Optional = []string{"--pr NUMBER (positive PR number)", "--channel cli|hosted", "--status attention|pending|all (default attention)", "--all (shorthand for --status all)", "--limit N (1-100, default 5)", "--cursor CURSOR (continue with the same filters)"}
		out.Semantics = []string{"Reads one compact newest-first page of retained project operations without provider work or automatic continuation. Defaults to attention: queued/preparing/posting/active/uncertain operations, held operations retaining an execution reservation, and completed native results awaiting adjudication/finalization or accepted fixes.", "--status pending selects provider work only; --all (or --status all) recovers lost operation receipts from history. These selectors are mutually exclusive. Mutable state is evaluated on each page; pagination does not promise a historical snapshot. Select reviews operation OPERATION_ID for detail and recovery; listing never requests or retries a review."}
		out.Example = "<bound launcher> reviews operations --pr 42 --all --limit 5"
		out.Documentation = "docs/review-operations.md"
	case "reviews operation":
		out.Usage = "<bound launcher> reviews operation OPERATION_ID [--wait-seconds N] [--diagnostics]"
		out.Required = []string{"OPERATION_ID"}
		out.Optional = []string{"--wait-seconds N (0-900, default 0)", "--diagnostics (full retained operation, configuration/attempt and capture diagnostics)"}
		out.Semantics = []string{"Default output is compact status: stage, reason, original operation/attempt IDs, discoverable evidence_id and next_action. With evidence, review_finished_at dates review finish and evidence_recorded_at dates controller retention; updated_at remains the operation transition. --diagnostics selects the full retained operation. Pending Hosted observer metadata reports actual process-local checks and the next scheduled check, not provider activity or completion; unknown after restart carries no check claim. Both are local reads without provider work or requesting a review. Positive waits can quietly retry refused local database read admission within the original selected deadline.", "Hosted hosted_observation_pending returns next_action wait_for_observation: the original trigger is issued and scheduled observation owns its result. Continue other work and check later; do not repost or immediately poll. An uncertain state ends the bounded result wait immediately. A capture hold does not prove the provider is still running: verify original provider completion and comparison before publication-safe fixes. Native adjudication/readiness wait for capture recovery; do not repost or grant credit. CLI capture_retention_failed does not prove output was lost; capture_publication_pending identifies a retained result awaiting browser publication. The local observer can finish complete retained CLI evidence without rerunning the process.", "Use reviews runs PR and reviews run RUN_ID for published history; reviews evidence EVIDENCE_ID reads known native evidence. There is no reviews attempt command. If uncertain work has no discoverable result, report the original operation/attempt IDs with health report controller_fault --reference OPERATION_ID; do not invent evidence IDs or start a replacement."}
		out.Semantics = append(out.Semantics, "Queued CLI quota waits and Hosted cooldowns preserve the same accepted request: retry_not_before is the earliest automatic recheck, not a start ETA or provider reset. wait.paused requires an explicit operation-control resume; project pause is independent. Keep the original request for unchanged intent. To change an authorized comparison/order, use successful queued-only operation-control cancellation before a fresh current-head/configuration request/key; respect the known cooldown because its timer is not transferred. Pause/resume cannot edit head or out-of-order intent. A later held target_changed is terminal: qualify the current open comparison and, if still authorized, use a fresh request/key and current configuration; pause/resume cannot change its head. Respect known cooldowns.")
		out.Example = "<bound launcher> reviews operation review_operation_0123456789abcdef0123456789abcdef --wait-seconds 40"
		out.Documentation = "docs/review-execution.md"
	case "reviews request":
		out.Usage = "<bound launcher> reviews request NUMBER --expect-config N --channel cli|hosted --head SHA --key KEY [options]"
		out.Required = []string{"NUMBER", "--expect-config N", "--channel cli|hosted", "--head SHA", "--key KEY"}
		out.Optional = []string{"--wait-seconds N (0-900, default 2)", "--out-of-order", "--override-file-limit"}
		out.Semantics = []string{"Explicitly requests one review against the asserted current target and configuration; requires existing project authority. Out-of-order skips predecessor progression only, preserving queue priority, target source, findings, limits and provider checks.", "--override-file-limit skips only the optional project file ceiling for this exact request. Source/path validation, provider restrictions, findings and allowances still apply. The operation retains the choice; changing it under the same key conflicts. A pending receipt is not completion. Read the retained operation by ID. Proven CLI quota exhaustion or Hosted cooldown retains this same operation for automatic recheck unless paused. CLI recheck time is a shared-account server schedule, not a provider reset or start ETA. It selects no extra CLI PR or round and earns no review credit. Historical held operations remain terminal.", "Optional review_size uses a stored count only for a matching observed head; otherwise the count and derived headroom are unknown. Admission checks the materialized comparison, not this preview. No extra source fetch is needed to fill it.", "Hosted hosted_allowance_reply_pending is a held preparation with no review trigger. FireController rechecks its query without posting for 10 minutes, then re-asks once and waits 30 minutes more before alerting and files one fresh request when CodeRabbit answers; meanwhile a new Hosted request for the same PR and head is refused with hosted_allowance_reply_waiting. reviews operation-control --action abandon_reply_wait ends that wait so one fresh request can post a new query. A late available reply never authorizes a review.", recovery}
		out.Example = "<bound launcher> reviews request 42 --expect-config 3 --channel hosted --head 0123456789abcdef0123456789abcdef01234567 --key review-42-hosted"
		out.Documentation = "docs/review-execution.md"
	case "reviews start":
		out.Usage = "<bound launcher> reviews start --channel cli|hosted --key KEY [--expect-pr NUMBER] [--wait-seconds N]"
		out.Required = []string{"--channel cli|hosted", "--key KEY"}
		out.Optional = []string{"--expect-pr NUMBER", "--wait-seconds N (0-900, default 2)"}
		out.Semantics = []string{"Selects the channel front and requests at most one review. An expected PR is an assertion, not permission to redirect selection. Does not accept --out-of-order or --override-file-limit. An accepted child retains its identity through proven CLI quota waits or Hosted cooldowns; automatic rechecks do not authorize another CLI PR or round.", "Retain the selection receipt and follow its original operation link; a pending receipt does not mean a review completed. A terminal held selection has no child: after addressing its source issue, a still-authorized fresh start uses a new key/current configuration. The old key replays its hold; never replace pending selections or selected child operations. Read it with reviews run-read --selection-id ID.", recovery}
		out.Example = "<bound launcher> reviews start --channel hosted --expect-pr 42 --key next-hosted-review"
		out.Documentation = "docs/review-round-controls.md"
	case "reviews run-read":
		out.Usage = "<bound launcher> reviews run-read --selection-id SELECTION_ID [--wait-seconds N]"
		out.Required = []string{"--selection-id SELECTION_ID (review_selection_ followed by exactly 32 lowercase hexadecimal characters)"}
		out.Optional = []string{"--wait-seconds N (0-900, default 0)"}
		out.Semantics = []string{"Reads one retained selection and its original linked operation when available. queued or selecting has no child operation yet; an empty operations list does not prove no selection is pending.", "A review_busy start was not accepted. Use the returned selection_id here or with MCP review_selection_read. Positive waiting only collects the same work; it never requests, cancels, retries or replaces a review. Held or empty selections are terminal."}
		out.Example = "<bound launcher> reviews run-read --selection-id review_selection_0123456789abcdef0123456789abcdef --wait-seconds 300"
		out.Documentation = "docs/review-round-controls.md"
	case "reviews obligations":
		out.Usage = "<bound launcher> reviews obligations list [--pr NUMBER] [--status open|resolved] [--limit N] [--cursor CURSOR] | read OBLIGATION_ID | retarget OBLIGATION_ID --expected-revision N (--pr NUMBER | --unassigned) --reason TEXT --key KEY"
		out.Semantics = []string{"Reads carried unfinished findings, routes and unsettled review results. They are retained obligations, not newly verified current code defects. Open obligations remain pending until deliberately resolved with evidence.", "Project writers can retarget an open carried route using its current revision and an explicit key. --pr selects one receiver; --unassigned leaves it open in the attention backlog. This changes current receivers, not imported provenance or resolution. Findings/results cannot be retargeted. Project writers can resolve an obligation with real evidence; imports require project write. No provider refresh or review request is performed.", recovery}
		out.Example = "<bound launcher> reviews obligations list --pr 3251 --status open"
		out.Documentation = "docs/adoption-obligations.md"
	case "reviews source-refresh":
		out.Usage = "<bound launcher> reviews source-refresh --pr NUMBER --head SHA --expect-config N --key KEY [--ci] [--readiness] [--wait-seconds N]"
		out.Semantics = []string{"Explicitly observe the exact comparison; does not request a review. Routine queue freshness is maintained by the automatic observer, not by this command. --ci and --readiness assess required checks for the selected base branch, not optional workflow health.", "Held default_base_changed means there is no selected unmerged parent but the PR targets a nondefault branch. Check and reconcile the PR base with its intended default branch, then refresh the new comparison. Do not change worker credentials for a comparison hold.", recovery}
		out.Example = "<bound launcher> reviews source-operation REFRESH_ID"
		out.Documentation = "docs/review-source.md"
	case "jobs checklist-set":
		out.Usage = "<bound launcher> jobs checklist-set JOB_ID --expect-revision N --expect-checklist-revision N --items JSON|--items-file PATH --key KEY"
		out.Required = []string{"JOB_ID", "--expect-revision N (current job revision)", "--expect-checklist-revision N (0 for absent checklist)", "exactly one of --items JSON or --items-file PATH", "--key KEY"}
		out.Semantics = []string{"Replace the complete ordered checklist when restructuring; each item has id, text and done. Empty [] clears it. Up to 100 items; existing IDs identify retained steps.", "Both job and checklist guards are required. This does not rewrite brief/progress or advance the job revision. Use checklist-item for one completion/reopen instead.", recovery}
		out.Example = "<bound launcher> jobs checklist-set JOB_ID --expect-revision 3 --expect-checklist-revision 0 --items-file /private/items.json --key checklist-plan-1"
		out.FileFields = map[string]string{"--items-file": "The file itself is a JSON array of {id,text,done} items, not an object wrapper."}
		out.Documentation = "docs/job-progress.md"
	case "jobs checklist-item":
		out.Usage = "<bound launcher> jobs checklist-item JOB_ID ITEM_ID --done true|false --expect-checklist-revision N --key KEY"
		out.Required = []string{"JOB_ID", "ITEM_ID", "--done true|false", "--expect-checklist-revision N", "--key KEY"}
		out.Semantics = []string{"Set only one existing item's completion. Use checklist revision from the current job read; no job revision or full checklist input is required. Other items, text and order remain unchanged.", "Unrelated job progress does not invalidate the checklist guard. A stale checklist revision is refused even if the boolean already matches; a current-revision no-op adds no history.", recovery}
		out.Example = "<bound launcher> jobs checklist-item JOB_ID verify --done true --expect-checklist-revision 2 --key checklist-verify-1"
		out.Documentation = "docs/job-progress.md"
	case "jobs create":
		out.Usage = "<bound launcher> jobs create --title TEXT --key KEY [options]"
		out.Required = []string{"--title TEXT", "--key KEY"}
		out.Optional = []string{"--brief TEXT | --brief-file PATH", "--worker WORKER_ID", "--status active|blocked|parked|completed"}
		out.Semantics = []string{"Brief files contain exact UTF-8 text, at most 32 KiB; empty is allowed. Use a regular file with owner-private POSIX permissions. Inline and file forms are mutually exclusive.", recovery}
		out.Example = "<bound launcher> jobs create --title 'Implement transport' --brief-file /private/brief.md --key job-create-1"
		out.Documentation = "docs/job-state.md"
	case "jobs revision":
		out.Usage = "<bound launcher> jobs revision JOB_ID REVISION"
		out.Required = []string{"JOB_ID", "REVISION (positive integer identifying one retained native job state)"}
		out.Semantics = []string{"Reads exactly one immutable history entry: revision, actor_id, original state including full brief, and created_at. No pagination, current notes/checklist context, provider work or writes.", "A missing retained revision returns not_found. No fallback to today's job, nearest revision or unimported source history. Use jobs read JOB_ID for current standing instructions."}
		out.Example = "<bound launcher> jobs revision job_0123456789abcdef0123456789abcdef 193"
		out.Documentation = "docs/job-state.md"
	case "jobs read":
		out.Usage = "<bound launcher> jobs read JOB_ID"
		out.Required = []string{"JOB_ID"}
		out.Semantics = []string{"Reads the full current brief/progress, remaining checklist and bounded pending job-note previews. Does not read worker inbox or job archives.", "Use jobs revision JOB_ID REVISION for a known historical full state. Use jobs history for one explicit oldest-first archive page; progress-history contains progress only."}
		out.Example = "<bound launcher> jobs read job_0123456789abcdef0123456789abcdef"
		out.Documentation = "docs/job-state.md"
	case "inbox help":
		out.Usage = "<bound launcher> inbox help"
		out.Optional = []string{"inbox list --help", "inbox snapshot --help", "inbox wait --help", "inbox sent --help", "inbox delivery --help", "inbox read --help", "inbox thread --help", "inbox send --help", "inbox seen --help", "inbox ack --help"}
		out.Semantics = []string{"Discover pending incoming messages with inbox list, or capture its event_cursor with inbox snapshot before a bounded inbox wait. Use inbox sent and delivery to inspect outgoing handoffs.", "Read selected bodies and conversation pages explicitly. Reads never mark messages seen or acknowledged; those changes require explicit keyed commands.", "All help is local; no profile, credential, file or network reads."}
		out.Example = "<bound launcher> inbox list --help"
		out.Documentation = "docs/message-events.md"
	case "vars help":
		out.Usage = "<bound launcher> vars list | get KEY | set KEY VALUE | unset KEY | history KEY"
		out.Optional = []string{"--project (set/unset/history: the bound project's override instead of the instance-wide value)", "--expect-revision N (set/unset)", "--key IDEMPOTENCY_KEY (set/unset; generated when omitted)", "--limit N --cursor CURSOR (history)"}
		out.Semantics = []string{"Operator variables are opaque strings that FireController stores and never interprets. A project override replaces the instance-wide value for that project.", "Any project credential reads; set and unset require administration, and instance-wide writes require an instance administrator. doctor includes the effective values.", "Keys: 1-64 bytes of a-z, 0-9, _ . - starting with a letter or digit. Values: 1-240 UTF-8 bytes. At most 32 set keys per scope.", "All help is local; no profile, credential, file or network reads."}
		out.Example = "<bound launcher> vars set provider_mode codex-low"
		out.Documentation = "docs/operator-variables.md"
	case "roles help":
		out.Usage = "<bound launcher> roles list | set NAME WORKER_ID --expect-revision N | set NAME --vacate --expect-revision N | history NAME"
		out.Optional = []string{"--key IDEMPOTENCY_KEY (set; generated when omitted)", "--limit N --cursor CURSOR (history)"}
		out.Semantics = []string{"A role is a named responsibility pointing at one worker. contact receives messages sent to project and notices nobody owns; review-queue-owner receives every review notice.", "inbox send --to role:NAME, project or job:JOB_ID reaches the current holder or assignee. Moving a role is one change, kept in history.", "All help is local; no profile, credential, file or network reads."}
		out.Example = "<bound launcher> roles set contact worker_0123 --expect-revision 0"
		out.Documentation = "docs/project-roles.md"
	case "health help":
		out.Usage = "<bound launcher> health list | read ISSUE_ID | resolve ISSUE_ID --note TEXT | settings | settings-set --home PROJECT_ID --operator WORKER_ID | test-push | report controller_fault --state open --reference ID --detail TEXT"
		out.Optional = []string{"--all --limit N (list)", "--key IDEMPOTENCY_KEY (resolve/settings-set/test-push; generated when omitted)"}
		out.Semantics = []string{"Instance health issues are recorded by the controller and sent to the operator workers of the operations home project; critical ones also go to a private phone push.", "Instance administrators, operator workers and managers of the home project read and resolve; only an instance administrator changes settings.", "report controller_fault tells whoever runs this FireController, from any project, that FireController itself misbehaved (a wrong import, a refused recovery that should work, an internal error); name the FireController ID in --reference and the error code and key facts in --detail instead of messaging a worker. wake_failed and wake_stuck are for the wake helper. A repeated open of the same kind and reference only bumps the one open issue.", "All help is local; no profile, credential, file or network reads."}
		out.Example = "<bound launcher> health list"
		out.Documentation = "docs/instance-health.md"
	case "notes help":
		out.Usage = "<bound launcher> notes help"
		out.Optional = []string{"notes list --help", "notes read --help", "notes add --help", "notes update --help", "notes history NOTE_ID [--limit N] [--cursor CURSOR]", "notes revision --help"}
		out.Semantics = []string{"Discover pending note previews with notes list, then read only selected full notes. Listing and reading never consume or dismiss notes.", "Use notes add or update for explicit keyed changes. History reads one bounded archive page; revision reads one exact retained note revision.", "All help is local; no profile, credential, file or network reads."}
		out.Example = "<bound launcher> notes list --help"
		out.Documentation = "docs/notes.md"
	case "inbox delivery":
		out.Usage = "<bound launcher> inbox delivery MESSAGE_ID"
		out.Required = []string{"MESSAGE_ID"}
		out.Semantics = []string{"Reads one current recipient receipt (seen/acknowledged) under the bound project, without the message body or a different worker’s inbox. No writes or provider work.", "Discover outgoing handoffs with inbox sent; use --all there to include already handled history."}
		out.Example = "<bound launcher> inbox delivery msg_0123456789abcdef0123456789abcdef"
		out.Documentation = "docs/message-events.md"
	case "inbox read":
		out.Usage = "<bound launcher> inbox read MESSAGE_ID"
		out.Required = []string{"MESSAGE_ID"}
		out.Semantics = []string{"Reads one immutable message body and its own metadata under the bound project/worker. No automatic conversation expansion, seen transition or acknowledgement.", "Find full IDs through inbox list; use inbox thread CONVERSATION_ID for deliberate surrounding context. Reads perform no provider work or writes."}
		out.Example = "<bound launcher> inbox read msg_0123456789abcdef0123456789abcdef"
		out.Documentation = "docs/development.md"
	case "inbox thread":
		out.Usage = "<bound launcher> inbox thread CONVERSATION_ID [--limit N] [--cursor CURSOR]"
		out.Required = []string{"CONVERSATION_ID"}
		out.Optional = []string{"--limit N (1-100, default 20)", "--cursor CURSOR"}
		out.Semantics = []string{"Reads one explicit conversation page containing full message bodies. Check has_more and use the returned cursor deliberately; no automatic pagination.", "Reading a thread never marks messages seen or acknowledged and performs no provider work or writes."}
		out.Example = "<bound launcher> inbox thread conv_0123456789abcdef0123456789abcdef --limit 20"
		out.Documentation = "docs/development.md"
	case "notes read", "notes revision":
		out.Usage = "<bound launcher> " + operation + " NOTE_ID"
		out.Required = []string{"NOTE_ID"}
		out.Semantics = []string{"Reads the selected full private note body and metadata. Does not consume or dismiss the note, expand histories or perform provider work."}
		out.Example = "<bound launcher> " + operation + " note_0123456789abcdef0123456789abcdef"
		if operation == "notes revision" {
			out.Usage += " REVISION"
			out.Required = append(out.Required, "REVISION (positive retained note revision)")
			out.Example += " 1"
			out.Semantics = append(out.Semantics, "Reads that immutable note revision, including recorded attribution; missing history never falls back to the current note.")
		}
		out.Documentation = "docs/notes.md"
	case "jobs status":
		out.Usage = "<bound launcher> jobs status JOB_ID"
		out.Required = []string{"JOB_ID"}
		out.Semantics = []string{"Reads compact current status, revision, worker and updated_at plus progress_summary (up to 1024 UTF-8 bytes), next and blocker (512 bytes each), explicit truncation flags and evidence_count. No evidence reference strings are included.", "Returns one coherent authorized snapshot without brief, checklist, notes, history, provider work or writes. Previews are status aids; use jobs read JOB_ID for complete working context before resuming."}
		out.Example = "<bound launcher> jobs status job_0123456789abcdef0123456789abcdef"
		out.Documentation = "docs/job-state.md"
	case "inbox ack", "inbox seen":
		out.Usage = "<bound launcher> " + operation + " MESSAGE_ID [MESSAGE_ID...] --key KEY | " + operation + " --through MESSAGE_ID --key KEY"
		out.Required = []string{"MESSAGE_ID (full message ID returned by inbox list or inbox read); several IDs (up to 500), or --through MESSAGE_ID for every pending message up to and including it, change your own messages in one call", "--key KEY"}
		out.Semantics = []string{"Only the bound actual recipient can change this message. Reading a message never changes seen or acknowledged state.", recovery}
		if operation == "inbox ack" {
			out.Usage += " [--worker WORKER_ID]"
			out.Optional = []string{"--worker WORKER_ID"}
			out.Semantics[0] = "Default acknowledgement uses the bound recipient. An explicit different recipient requires project manager/admin access and preserves the actual acting worker; no identity switch. Reading never acknowledges."
			out.Semantics = append(out.Semantics, "Explicitly acknowledges the message and also establishes seen state. Acknowledgement is available through CLI and MCP inbox_ack.")
		} else {
			out.Semantics = append(out.Semantics, "Explicitly marks the message seen without acknowledging it. Seen messages remain pending until acknowledged.")
		}
		out.Example = "<bound launcher> " + operation + " msg_0123456789abcdef0123456789abcdef --key message-state-1"
		out.Documentation = "docs/development.md"
	case "inbox send":
		out.Usage = "<bound launcher> inbox send --to WORKER_ID (--body TEXT | --body-file PATH) --key KEY [--reply-to MESSAGE_ID]"
		out.Required = []string{"--to WORKER_ID", "--body TEXT | --body-file PATH", "--key KEY"}
		out.Optional = []string{"--reply-to MESSAGE_ID"}
		out.Semantics = []string{"The body must be nonblank UTF-8 and at most 16 KiB. Body files preserve exact text and must be regular with owner-private POSIX permissions. Inline and file forms are mutually exclusive.", "Send to a worker in this project, or to role:NAME (that role's holder), project (the contact role) or job:JOB_ID (the job's assignee); use a message rather than a job note when you need an answer. --reply-to retains the existing conversation; reads never mark a message seen or acknowledged.", recovery}
		out.Example = "<bound launcher> inbox send --to WORKER_ID --body-file /private/message.md --key message-1"
		out.Documentation = "docs/development.md"
	case "inbox wait":
		out.Usage = "<bound launcher> inbox wait --cursor EVENT_CURSOR [--limit N] [--wait-seconds N]"
		out.Required = []string{"--cursor EVENT_CURSOR (event_cursor from inbox snapshot or cursor from a prior successful wait; not inbox.cursor pagination)"}
		out.Optional = []string{"--limit N (1-100, default 20)", "--wait-seconds N (1-900, default 300)"}
		out.Semantics = []string{"One quiet bounded wait returns new incoming-message or job-assignment event metadata, or an empty timed_out result with a continuation cursor. Full message bodies require inbox read MESSAGE_ID; this is not a pending-inbox query.", "No automatic retry, reconnect, pagination or acknowledgment occurs; reads never acknowledge or mark messages seen. On error retain the saved cursor, then retry the wait or read the bound-worker inbox when the service is available."}
		out.Example = "<bound launcher> inbox wait --cursor saved-event-cursor --wait-seconds 300"
		out.Documentation = "docs/message-wait.md"
	case "inbox list", "inbox snapshot", "inbox sent":
		out.Usage = "<bound launcher> " + operation + " [--limit N] [--cursor CURSOR] [--unread] [--unacknowledged] [--newest] | <bound launcher> " + operation + " [--limit N] [--cursor CURSOR] [--newest] --all"
		out.Optional = []string{"--limit N (1-100)", "--cursor CURSOR (inbox pagination)", "--unread", "--unacknowledged (default)", "--newest (latest pending first, including seen-but-unhandled)", "--all (cannot combine with --unread or --unacknowledged)"}
		out.Semantics = []string{"Reads one compact inbox page; --worker selects a same-project worker. Defaults to pending, unacknowledged messages, including seen-but-unhandled messages; --unread narrows to unseen pending messages, not all pending work. --all includes handled history.", "Pages default to oldest-first insertion order. --newest reads newest first without hiding or acknowledging older work. Continue has_more with cursor for the same worker and same filters/order. The bound-worker inbox snapshot also returns event_cursor for later arrivals via inbox events or inbox wait; this is not an inbox pagination cursor.", "No provider work, automatic pagination, message seen update or acknowledgment occurs. Read selected full message bodies with inbox read MESSAGE_ID."}
		out.Example = "<bound launcher> " + operation + " --unread --limit 20"
		if operation == "inbox sent" {
			out.Semantics[0] = "Reads the selected sender’s outgoing handoffs (default bound worker), including recipient and current seen/acknowledged state. Defaults to pending; --all includes handled history. Read-only and never acknowledges for a recipient."
			out.Semantics[1] = "Continue with the returned outbox cursor and the same filters/order. Incoming and outgoing cursors are distinct. Use inbox delivery MESSAGE_ID for one exact receipt without reading message bodies."
		}
		if operation == "inbox snapshot" {
			out.Semantics[0] = "Reads one compact inbox page plus event_cursor from the same snapshot. Defaults to pending, unacknowledged messages, including seen-but-unhandled messages; --unread narrows to unseen pending messages, not all pending work. --all includes handled history."
			out.Semantics[1] = "Pages default to oldest-first insertion order. --newest reads newest first without hiding or acknowledging older work. Continue inbox.has_more with inbox.cursor and the same filters/order. event_cursor is a separate watermark for inbox events or inbox wait to discover later arrivals; it is not an inbox pagination cursor."
			out.Example = "<bound launcher> inbox snapshot --unacknowledged --limit 20"
		}
		out.Documentation = "docs/message-events.md"
	case "jobs update":
		out.Usage = "<bound launcher> jobs update JOB_ID --expect-revision N --key KEY [changes]"
		out.Required = []string{"JOB_ID", "--expect-revision N", "--key KEY", "at least one optional edit"}
		out.Optional = []string{"--title TEXT", "--brief TEXT | --brief-file PATH", "--worker WORKER_ID", "--status active|blocked|parked|completed", "--progress TEXT | --progress-file PATH", "--next TEXT | --next-file PATH", "--blocker TEXT | --blocker-file PATH", "--evidence REF (repeat up to 10)", "--blocked-by JOB_ID (repeat up to 20)"}
		out.Semantics = []string{guard, "Empty --brief, --worker, --progress, --next or --blocker clears that field; title cannot be empty. A sole --evidence '' clears evidence; otherwise supplied evidence replaces the complete reference list. History is automatic.", "Each --blocked-by value is one literal job ID, not a comma-separated list or file. Supplied values replace the complete dependency list; omission preserves it. A sole --blocked-by \"\" clears dependencies; empty values mixed with other values are invalid. Dependencies do not change job status.", "Text files preserve exact UTF-8; each conflicts with its matching inline flag. Use regular owner-private files. Brief: 32 KiB; progress/next: 8 KiB each; blocker: 4 KiB; combined progress including evidence: 16 KiB. Empty files clear valid fields.", recovery}
		out.Example = "<bound launcher> jobs update JOB_ID --expect-revision 3 --key job-next-1 --next 'Run focused validation'"
		out.Documentation = "docs/job-state.md"
	case "notes list":
		out.Usage = "<bound launcher> notes list [scope and filters] [--limit N] [--cursor CURSOR]"
		out.Optional = []string{"--worker WORKER_ID (select another worker in the bound project)", "--all-workers (project scope; exclusive with --worker and --direct-only)", "--direct-only (only notes naming the selected worker; omit assigned-job notes)", "--job JOB_ID", "--phase TEXT (exact label)", "--kind reminder|source", "--status pending|consumed|dismissed|all (default pending)", "--limit N (1-100, default 20)", "--cursor CURSOR (continue the same filters and scope)"}
		out.Semantics = []string{"Defaults to pending notes naming the bound worker or a job currently assigned to it. An explicit --job selects all notes for that exact job, independently of worker defaults or assignment. Phase, kind and status still filter within that job.", "Continue notes from jobs read with --job JOB_ID and its cursor; no --all-workers flag is needed. Plain worker discovery keeps its existing scope.", "Returns compact body_preview and body_truncated with cursor and has_more; no automatic pagination, full bodies, writes or provider work. Read selected full content with notes read NOTE_ID; listing never consumes notes."}
		out.Example = "<bound launcher> notes list --job JOB_ID --limit 20"
		out.Documentation = "docs/notes.md"
	case "notes add", "notes update":
		out.Optional = []string{"--worker WORKER_ID | --clear-worker", "--job JOB_ID", "--phase TEXT", "--kind reminder|source"}
		out.Semantics = []string{"Exactly one of --body TEXT or --body-file PATH when supplying body; body must be nonblank UTF-8, at most 16 KiB. A body file must be regular and owner-private on POSIX.", "New notes and explicit scope edits require an existing same-project worker or job attachment. Phase is only an optional label, not a sufficient attachment. No current job is inferred. Retained phase-only notes can still be consumed without a scope edit.", recovery}
		if operation == "notes add" {
			out.Usage = "<bound launcher> notes add (--body TEXT | --body-file PATH) --key KEY [scope]"
			out.Required = []string{"--body TEXT | --body-file PATH", "--key KEY"}
			out.Semantics = append(out.Semantics, "Defaults to the bound worker and kind reminder. --clear-worker removes the default worker and requires --job; --phase may label that attachment.")
			out.Example = "<bound launcher> notes add --body 'Revisit after the API settles' --key reminder-1"
		} else {
			out.Usage = "<bound launcher> notes update NOTE_ID --expect-revision N --key KEY [changes]"
			out.Required = []string{"NOTE_ID", "--expect-revision N", "--key KEY", "at least one optional edit"}
			out.Optional = append(out.Optional, "--body TEXT | --body-file PATH", "--clear-job", "--clear-phase", "--status pending|consumed|dismissed", "--reason TEXT")
			out.Semantics = append(out.Semantics, guard, "Use --clear-worker/--clear-job/--clear-phase instead of empty scope values; each conflicts with its corresponding value flag. Consuming needs no unchanged body. Dismissal requires a nonblank --reason; pending/consumed cannot have a nonempty reason.")
			out.Example = "<bound launcher> notes update NOTE_ID --expect-revision 2 --key reminder-consumed-1 --status consumed"
		}
		out.Documentation = "docs/notes.md"
	case "items set", "items create", "items link", "items unlink", "items upsert", "milestones create", "milestones set":
		out.Usage = "<bound launcher> " + operation + " KEY"
		out.Required = []string{"KEY (items/milestones key, e.g. v1 or GR-2.1)"}
		out.Optional = []string{"--key KEY (generated when omitted)"}
		out.Semantics = []string{"Writes are keyed upserts or set changes: repeating one converges on the same state and returns outcome unchanged."}
		switch operation {
		case "items create", "milestones create", "items set", "milestones set":
			out.Optional = append(out.Optional, "--description TEXT", "--position N")
			if strings.HasPrefix(operation, "items ") {
				out.Optional = append(out.Optional, "--status planned|active|blocked|deferred|done|dropped", "--milestone KEY", "--parent KEY", "--labels a,b", "--revisit-when TEXT")
			} else {
				out.Optional = append(out.Optional, "--target-date YYYY-MM-DD")
			}
			if strings.HasSuffix(operation, " create") {
				out.Usage += " --title TEXT [options]"
				out.Required = append(out.Required, "--title TEXT")
				out.Semantics = append(out.Semantics, "Create-only revision 0 is implicit; no --expect-revision flag.")
				out.Example = "<bound launcher> " + operation + " v1 --title Release"
			} else {
				out.Usage += " [changes]"
				out.Required = append(out.Required, "at least one change")
				out.Optional = append(out.Optional, "--title TEXT", "--expect-revision N (optional positive guard; required for --title/--description)")
				out.Semantics = append(out.Semantics, "Omitted fields stay unchanged. Title and description edits require the current positive --expect-revision.")
				if operation == "items set" {
					out.Optional = append(out.Optional, "--clear-milestone", "--clear-parent", "--add-labels a,b", "--remove-labels a,b")
					out.Example = "<bound launcher> items set GR-2.1 --status done"
				} else {
					out.Optional = append(out.Optional, "--state open|closed")
					out.Example = "<bound launcher> milestones set v1 --state closed"
				}
			}
		case "items link", "items unlink":
			out.Usage += " TYPE:REF [options]"
			out.Required = append(out.Required, "TYPE:REF")
			out.Optional = append(out.Optional, "--expect-revision N (optional positive guard)", "--role delivers|proof|blocks|related")
			out.Semantics = append(out.Semantics, "Types: job, pr, route, note, item, url; pr:N uses the project repository. Link defaults to role delivers. Unlink without --role removes every role.")
			if operation == "items link" {
				out.Optional = append(out.Optional, "--label TEXT")
			}
			out.Example = "<bound launcher> " + operation + " GR-2.1 pr:42"
		case "items upsert":
			out.Usage = "<bound launcher> items upsert --file ABSOLUTE_JSON_PATH [--key KEY]"
			out.Required = []string{"--file ABSOLUTE_JSON_PATH"}
			out.Semantics = append(out.Semantics, "Declares up to 20 milestones and 100 items atomically from a JSON batch file. Record keys and optional revision guards belong in the batch, not positional arguments or --expect-revision.")
			out.Example = "<bound launcher> items upsert --file /private/batch.json"
		}
		out.Documentation = "docs/tracking.md"
	case "map update":
		out.Usage = "<bound launcher> map update ENTRY_ID --expect-revision N --file /absolute/changes.json --key KEY"
		out.Required = []string{"ENTRY_ID", "--expect-revision N", "--file ABSOLUTE_PATH", "--key KEY"}
		out.Semantics = []string{guard, "The regular JSON file is at most 64 KiB and contains only changed fields, not an entry wrapper. Unknown, duplicate and null fields are refused. Kind cannot change.", "Empty optional text/arrays clears where valid for the entry kind. Selected arrays replace that array; existing phase IDs must be retained (archive phases instead of deleting).", recovery}
		out.FileFields = map[string]string{"title": "Nonblank title", "description": "Project narrative", "state": "Editorial state", "where": "Workstream position", "next": "Workstream milestone", "trigger": "Return-point reconsideration trigger", "phases": "Ordered workstream phases: id, name, state, archived", "links": "Links: label, url", "archived": "Boolean", "position": "Integer 0-1000000"}
		out.FileExample = map[string]any{"state": "In progress"}
		out.Example = "<bound launcher> map update ENTRY_ID --expect-revision 3 --file /private/changes.json --key project-state-1"
		out.Documentation = "docs/project-map.md"
	case "publication prepare":
		out.Usage = "<bound launcher> publication prepare --file /absolute/changes.json --output /absolute/new-approved.json"
		out.Required = []string{"--file ABSOLUTE_PATH", "--output NEW_ABSOLUTE_PATH"}
		out.Semantics = []string{"Administrator only. Reads approved content and selected public revisions, previews the result, and saves an exact owner-private apply file; does not publish. No --key or revision CLI flag.", "The owner-private regular plan file is at most 8 KiB: current expected_revision plus at least one edit. Omitted content stays unchanged; null, unknown and duplicate fields are refused. Output must be new, in an existing directory, and different from input; never overwrites.", "Selections use upsert/remove lists, not full replacements. Pin explicit job-summary/map revisions. Remove by selection key (reviews by PR number); description '' clears description.", "Retain the prepared file and returned preview_sha256. Apply separately with an explicit key; after uncertain apply retry that same key, exact file, hash and binding."}
		out.FileFields = map[string]string{"expected_revision": "Required current publication configuration revision (>=1)", "description": "Optional public description", "job_refs": "upsert: key/job_id/summary_revision; remove: keys", "map_refs": "upsert: key/entry_id/revision; remove: keys", "worker_refs": "upsert: key/worker_id/label; remove: keys", "reviews": "upsert: number/title/url; remove: PR numbers"}
		out.FileExample = map[string]any{"expected_revision": 2, "description": "Our project direction"}
		out.Example = "<bound launcher> publication prepare --file /private/changes.json --output /private/approved.json"
		out.Next = "Review the prepared publication, then publication apply --file PREPARED_FILE --preview-sha256 RETURNED_HASH --key KEY. Use publication preview --file PREPARED_FILE to recover a lost preview hash."
		out.Documentation = "docs/public-site.md"
	default:
		return discoveryOperationHelp(operation)
	}
	switch operation {
	case "inbox list", "inbox sent", "workers pause-state", "workers pause-history", "workers pause", "workers resume", "workers role", "workers role-set", "jobs primary", "jobs primary-history", "jobs primary-set", "jobs primary-clear":
		out.Optional = append(out.Optional, "--worker WORKER_ID (same-project target; omitted uses bound worker)")
		out.Semantics = append(out.Semantics, "The target worker is a resource selector. The selected profile's acting worker and project remain unchanged.")
	}
	group := strings.TrimSuffix(operation, " help")
	if children, ok := discoveryGroups[group]; ok {
		for _, child := range strings.Fields(children) {
			entry := group + " " + child + " --help"
			found := false
			for _, existing := range out.Optional {
				if existing == entry {
					found = true
					break
				}
			}
			if !found {
				out.Optional = append(out.Optional, entry)
			}
		}
	}
	return out, true
}
