package cli

import (
	"context"
	"encoding/json"
	"io"
	"strconv"
	"strings"

	"github.com/FireController-FireDevOps/FireController/internal/client"
)

// lifecycleInvocation covers manager-run project setup and lifecycle:
//
//	projects list [--archived]
//	projects create --name TEXT --repository OWNER/REPO [--handle H] [--worker NAME] [--watch-branch B]... --key KEY
//	projects watched-branches [--project ID]
//	projects watched-branches-set --revision N [--branch B]... [--project ID] --key KEY
//	projects repository-set --repository OWNER/REPO [--project ID] --key KEY
//	projects archive|restore [--project ID] --key KEY
//	projects delete --confirm HANDLE [--project ID] --key KEY
//	credentials list [--project ID]
//	credentials label CREDENTIAL_ID (--label TEXT | --clear) [--project ID] --key KEY
//	credentials add CREDENTIAL_ID --permission P... [--worker W]... [--project ID] --key KEY
//	workers restore WORKER_ID [--project ID] --key KEY
//	workers wake-clear [WORKER_ID] --key KEY
//	workers wake-claim [WORKER_ID] --kind K [--host H] --target T [--host-wake] --key KEY
//
// --project addresses another project the same credential manages, such as
// one just created; it sends no acting worker there.
type lifecycleInvocation struct {
	operation, key, id, project, confirm string
	repository                           string
	label                                string
	archived                             bool
	create                               client.CreateProjectRequest
	claim                                client.WakeLocationClaim
	add                                  client.AddProjectCredentialRequest
	watched                              client.ReplaceWatchedBranchesRequest
}

func lifecycleOperation(operation string) bool {
	switch operation {
	case "projects list", "projects create", "projects watched-branches", "projects watched-branches-set", "projects repository-set", "projects archive", "projects restore", "projects delete", "credentials list", "credentials add", "credentials label", "workers restore", "workers wake-clear", "workers wake-claim":
		return true
	}
	return false
}

func parseLifecycle(operation string, args []string) (*lifecycleInvocation, bool) {
	in := &lifecycleInvocation{operation: operation}
	allowed := map[string]bool{"--key": true, "--project": true}
	repeat := map[string]bool{}
	positions := 0
	switch operation {
	case "projects list":
		allowed = map[string]bool{"--archived": true}
	case "projects create":
		allowed = map[string]bool{"--key": true, "--name": true, "--repository": true, "--handle": true, "--worker": true, "--watch-branch": true}
		repeat["--watch-branch"] = true
	case "projects watched-branches":
		allowed = map[string]bool{"--project": true}
	case "projects watched-branches-set":
		allowed["--revision"], allowed["--branch"] = true, true
		repeat["--branch"] = true
	case "projects repository-set":
		allowed["--repository"] = true
	case "projects archive", "projects restore":
	case "projects delete":
		allowed["--confirm"] = true
	case "credentials list":
		allowed = map[string]bool{"--project": true}
	case "credentials add":
		allowed["--permission"], allowed["--worker"] = true, true
		repeat["--permission"], repeat["--worker"] = true, true
		positions = 1
	case "workers restore":
		positions = 1
	case "credentials label":
		allowed["--label"], allowed["--clear"] = true, true
		positions = 1
	case "workers wake-clear":
		positions = -1
	case "workers wake-claim":
		allowed["--kind"], allowed["--host"], allowed["--target"], allowed["--host-wake"] = true, true, true, true
		positions = -1
	default:
		return nil, false
	}
	values := map[string][]string{}
	var positional []string
	for i := 0; i < len(args); i++ {
		if !strings.HasPrefix(args[i], "-") {
			positional = append(positional, args[i])
			continue
		}
		flag, value, assigned := strings.Cut(args[i], "=")
		if !allowed[flag] || len(values[flag]) > 0 && !repeat[flag] {
			return nil, false
		}
		if flag == "--archived" || flag == "--clear" || flag == "--host-wake" {
			if assigned {
				return nil, false
			}
			values[flag] = []string{"true"}
			continue
		}
		if !assigned {
			i++
			if i >= len(args) || strings.HasPrefix(args[i], "-") {
				return nil, false
			}
			value = args[i]
		}
		if value == "" {
			return nil, false
		}
		values[flag] = append(values[flag], value)
	}
	switch {
	case positions == -1 && len(positional) <= 1:
		if len(positional) == 1 {
			in.id = positional[0]
		}
	case len(positional) != positions:
		return nil, false
	case positions == 1:
		in.id = positional[0]
		if !validResourceID(in.id) {
			return nil, false
		}
	}
	first := func(flag string) string {
		if v := values[flag]; len(v) > 0 {
			return v[0]
		}
		return ""
	}
	in.key, in.project, in.confirm = first("--key"), first("--project"), first("--confirm")
	in.archived = first("--archived") == "true"
	if allowed["--key"] && !validMutationKey(in.key) {
		return nil, false
	}
	if in.project != "" && !validResourceID(in.project) {
		return nil, false
	}
	switch operation {
	case "projects create":
		in.create = client.CreateProjectRequest{Name: first("--name"), Repository: first("--repository"), Handle: first("--handle"), WorkerName: first("--worker"), WatchedBranches: values["--watch-branch"]}
		if client.ValidateCreateProject(in.create) != nil {
			return nil, false
		}
	case "projects watched-branches-set":
		revision, err := strconv.ParseInt(first("--revision"), 10, 64)
		in.watched = client.ReplaceWatchedBranchesRequest{ExpectedRevision: revision, Branches: values["--branch"]}
		if err != nil || revision < 0 || !client.ValidWatchedBranches(in.watched.Branches) {
			return nil, false
		}
		if in.watched.Branches == nil {
			in.watched.Branches = []string{}
		}
	case "projects repository-set":
		in.repository = first("--repository")
		if in.repository == "" {
			return nil, false
		}
	case "projects delete":
		if in.confirm == "" {
			return nil, false
		}
	case "workers wake-clear", "workers wake-claim":
		if in.project != "" && in.id == "" || in.id != "" && !validResourceID(in.id) {
			return nil, false
		}
		if operation == "workers wake-claim" {
			in.claim = client.WakeLocationClaim{Kind: first("--kind"), Host: first("--host"), Target: first("--target"), HostWake: first("--host-wake") != ""}
			if client.ValidateWakeLocationClaim(in.claim) != nil {
				return nil, false
			}
		}
	case "credentials label":
		in.label = first("--label")
		if (in.label == "") == (first("--clear") == "") || client.ValidateCredentialLabel(in.id, in.label) != nil {
			return nil, false
		}
	case "credentials add":
		in.add = client.AddProjectCredentialRequest{Permissions: values["--permission"], WorkerIDs: values["--worker"]}
		if client.ValidateAddProjectCredential(in.id, in.add) != nil {
			return nil, false
		}
	}
	return in, true
}

func executeLifecycle(ctx, parent context.Context, c *client.Client, in *lifecycleInvocation, stdout, stderr io.Writer) int {
	target := c
	if in.project != "" {
		var err error
		if target, err = c.ForProject(in.project); err != nil {
			return reportClientError(stderr, err, parent)
		}
	}
	var v any
	var err error
	switch in.operation {
	case "projects list":
		v, err = c.ListProjects(ctx, in.archived, client.PageOptions{Limit: 100})
	case "projects create":
		v, err = c.CreateProject(ctx, in.key, in.create)
	case "projects watched-branches":
		v, err = target.WatchedBranches(ctx)
	case "projects watched-branches-set":
		v, err = target.ReplaceWatchedBranches(ctx, in.key, in.watched)
	case "projects repository-set":
		v, err = target.FollowProjectRepository(ctx, in.key, in.repository)
	case "projects archive":
		v, err = target.ArchiveProject(ctx, in.key)
	case "projects restore":
		v, err = target.RestoreProject(ctx, in.key)
	case "projects delete":
		v, err = target.DeleteProject(ctx, in.key, in.confirm)
	case "credentials list":
		v, err = target.ProjectCredentials(ctx)
	case "credentials add":
		v, err = target.AddProjectCredential(ctx, in.key, in.id, in.add)
	case "credentials label":
		v, err = target.LabelProjectCredential(ctx, in.key, in.id, in.label)
	case "workers restore":
		v, err = target.RestoreWorker(ctx, in.key, in.id)
	case "workers wake-claim":
		if in.id != "" {
			v, err = target.ClaimWakeLocation(ctx, in.key, in.claim, in.id)
		} else {
			v, err = c.ClaimWakeLocation(ctx, in.key, in.claim)
		}
	case "workers wake-clear":
		if in.id != "" {
			v, err = target.ClearWakeLocation(ctx, in.key, in.id)
		} else {
			v, err = c.ClearWakeLocation(ctx, in.key)
		}
	}
	if err != nil {
		return reportClientError(stderr, err, parent)
	}
	b, err := json.Marshal(v)
	if err == nil {
		b = append(b, '\n')
		var n int
		n, err = stdout.Write(b)
		if n != len(b) && err == nil {
			err = io.ErrShortWrite
		}
	}
	if err != nil {
		return reportDetails(stderr, ExitConfig, diagnostic{Code: "output_failed", Message: "The result could not be written.", Action: "Retain the exact request, binding and key; repeat the same key to read its receipt.", OutcomeUnknown: true})
	}
	return ExitSuccess
}

func lifecycleHelp(operation string) (operationHelpResponse, bool) {
	out := operationHelpResponse{Usage: "<bound launcher> " + operation, Required: []string{}, Optional: []string{}, Documentation: "docs/project-lifecycle.md",
		Semantics: []string{"Project manager operations with your own credential. --project PROJECT_ID addresses another project you manage (such as one you just created) without an acting worker there.", "Retain the exact request and key after an unknown outcome; repeating the same key returns the original receipt."}}
	project := "--project PROJECT_ID (default: the bound project)"
	switch operation {
	case "projects help":
		out.Usage = "<bound launcher> projects help"
		out.Optional = []string{"projects list --help", "projects create --help", "projects watched-branches --help", "projects watched-branches-set --help", "projects repository-set --help", "projects archive --help", "projects restore --help", "projects delete --help"}
	case "projects list":
		out.Usage += " [--archived]"
		out.Optional = []string{"--archived (include archived projects)"}
		out.Semantics = []string{"Projects your credential can read; the instance administrator sees all. Archived projects are hidden unless --archived."}
	case "projects create":
		out.Usage += " --name TEXT --repository OWNER/REPO [--handle HANDLE] [--worker NAME] [--watch-branch BRANCH]... --key KEY"
		out.Required = []string{"--name TEXT", "--repository OWNER/REPO (GitHub)", "--key KEY"}
		out.Optional = []string{"--handle HANDLE (lowercase, digits and -)", "--worker NAME (create the first worker too)", "--watch-branch BRANCH (repeat; usually main and develop: a red head CI alerts the operators)"}
		out.Semantics = append(out.Semantics, "Needs a credential that manages a project (not a connector). Your credential becomes a manager of the new project. One repository belongs to one project: an archived project keeps its repository; delete it to reuse the repository.")
	case "projects watched-branches":
		out.Usage += " [--project PROJECT_ID]"
		out.Optional = []string{project}
		out.Semantics = []string{"The branches whose head CI the instance health monitor watches, and the revision to pass when replacing them."}
		out.Documentation = "docs/instance-health.md"
	case "projects watched-branches-set":
		out.Usage += " --revision N [--branch BRANCH]... [--project PROJECT_ID] --key KEY"
		out.Required, out.Optional = []string{"--revision N (current revision; 0 if never set)", "--key KEY"}, []string{"--branch BRANCH (repeat, up to ten; none watches nothing)", project}
		out.Semantics = append(out.Semantics, "Project writer: replace the watched branches. A watched branch whose head CI goes red opens a branch_ci_failed health issue for the operators; it clears when the head is green or the branch is unwatched.")
		out.Documentation = "docs/instance-health.md"
	case "projects repository-set":
		out.Usage += " --repository OWNER/REPO [--project PROJECT_ID] --key KEY"
		out.Required, out.Optional = []string{"--repository OWNER/REPO (the new GitHub name)", "--key KEY"}, []string{project}
		out.Semantics = append(out.Semantics, "Project manager: after a GitHub transfer or rename, record the repository's new name. The server verifies it is the same repository ID; a different repository is refused.")
	case "projects archive":
		out.Usage += " [--project PROJECT_ID] --key KEY"
		out.Required, out.Optional = []string{"--key KEY"}, []string{project}
		out.Semantics = append(out.Semantics, "Hide the project and make it read-only for everyone, keeping all data and its repository. Restore undoes it.")
	case "projects restore":
		out.Usage += " [--project PROJECT_ID] --key KEY"
		out.Required, out.Optional = []string{"--key KEY"}, []string{project}
		out.Semantics = append(out.Semantics, "Make an archived project visible and writable again.")
	case "projects delete":
		out.Usage += " --confirm HANDLE [--project PROJECT_ID] --key KEY"
		out.Required, out.Optional = []string{"--confirm HANDLE (the project's handle)", "--key KEY"}, []string{project}
		out.Semantics = append(out.Semantics, "Permanent. The server first writes a full database snapshot (newest five kept in the data directory under project-deletions/), then removes every record of the project and frees its repository. Credentials left with no project are revoked.")
	case "credentials list":
		out.Usage += " [--project PROJECT_ID]"
		out.Optional = []string{project}
		out.Semantics = []string{"Project manager: active credential grants here, with kind (personal or connector), permissions, connector workers, OAuth app name and the other projects you share with each credential."}
	case "credentials add":
		out.Usage += " CREDENTIAL_ID --permission read [--permission write|manage] [--worker WORKER_ID|*]... [--project PROJECT_ID] --key KEY"
		out.Required = []string{"CREDENTIAL_ID (from credentials list in a project you manage)", "--permission (repeat)", "--key KEY"}
		out.Optional = []string{"--worker WORKER_ID or * (required for a connector: the workers it may act as here)", project}
		out.Semantics = append(out.Semantics, "Give an existing login or connector (including an OAuth app) access to this project, keeping its token. Allowed for your own credential or one in another project you manage. A browser sign-in picks up the new project after signing in again; a connector sees it on its next call.")
	case "credentials label":
		out.Usage += " CREDENTIAL_ID (--label TEXT | --clear) [--project PROJECT_ID] --key KEY"
		out.Required, out.Optional = []string{"CREDENTIAL_ID", "--label TEXT (1-80 characters) or --clear", "--key KEY"}, []string{project}
		out.Semantics = append(out.Semantics, "Project manager: name a login or connector that has access here so it can be told apart in credentials list and the Access panel. The label is shared across projects and grants nothing.")
	case "workers restore":
		out.Usage += " WORKER_ID [--project PROJECT_ID] --key KEY"
		out.Required, out.Optional = []string{"WORKER_ID", "--key KEY"}, []string{project}
		out.Semantics = append(out.Semantics, "Project writer: undo a worker retirement if no active worker has its name.")
	case "workers wake-claim":
		out.Usage += " [WORKER_ID] --kind codex|claude|routine [--host HOST] --target TARGET [--host-wake] [--project PROJECT_ID] --key KEY"
		out.Required, out.Optional = []string{"--kind codex|claude|routine", "--target (Codex thread ID, Claude Code session ID, or trig_ routine ID)", "--key KEY"}, []string{"--host HOST (hostname; required for codex and claude, omitted for routine)", "WORKER_ID (default: the bound worker; required with --project)", "--host-wake (accepted and ignored: a worker's own Codex claim is served to host wake helpers automatically)", project}
		out.Semantics = []string{"Project writer: say which chat this worker's agent lives in, so the local wake helper wakes it. The newest claim wins. See docs/worker-wake.md."}
		out.Documentation = "docs/worker-wake.md"
	case "workers wake-clear":
		out.Usage += " [WORKER_ID] [--project PROJECT_ID] --key KEY"
		out.Required, out.Optional = []string{"--key KEY"}, []string{"WORKER_ID (default: the bound worker; required with --project)", project}
		out.Semantics = []string{"Project writer: remove a worker's wake claim so wakes stop until the next claim. See docs/worker-wake.md."}
		out.Documentation = "docs/worker-wake.md"
	default:
		return operationHelpResponse{}, false
	}
	return out, true
}
