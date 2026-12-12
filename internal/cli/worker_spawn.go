package cli

import (
	"strconv"

	"github.com/FireController-FireDevOps/FireController/internal/workerspawn"
)

func parseWorkerSpawn(in *ownerManagementInvocation, args []string) (*ownerManagementInvocation, bool) {
	allowed := map[string]bool{
		"--name": true, "--job": true, "--expect-revision": true, "--title": true, "--key": true,
		"--host": true, "--kind": true, "--cwd": true, "--model": true, "--effort": true, "--permission-mode": true,
	}
	files := map[string]int{"--role-brief": workerspawn.MaxRoleBrief, "--brief": workerspawn.MaxJobBrief, "--extra-instructions": workerspawn.MaxExtraInstructions}
	for flag := range files {
		allowed[flag], allowed[flag+"-file"] = true, true
	}
	values, ok := uniqueFlags(args, allowed)
	if !ok || !validMutationKey(values["--key"]) {
		return nil, false
	}
	for flag := range files {
		if values[flag] != "" && values[flag+"-file"] != "" {
			return nil, false
		}
	}
	if ok, _ := loadTextFiles(values, files); !ok {
		return nil, false
	}
	var revision int64
	if raw := values["--expect-revision"]; raw != "" {
		var err error
		revision, err = strconv.ParseInt(raw, 10, 64)
		if err != nil || revision <= 0 {
			return nil, false
		}
	}
	in.key = values["--key"]
	in.spawn = workerspawn.Request{
		Name: values["--name"], JobID: values["--job"], ExpectedRevision: revision,
		Title: values["--title"], Brief: values["--brief"], RoleBrief: values["--role-brief"],
		Host: values["--host"], Kind: values["--kind"], Cwd: values["--cwd"], Model: values["--model"], Effort: values["--effort"],
		PermissionMode: values["--permission-mode"], ExtraInstructions: values["--extra-instructions"],
	}
	return in, in.spawn.Valid()
}
