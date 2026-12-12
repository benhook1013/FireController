package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/mergegate"
	"github.com/FireController-FireDevOps/FireController/internal/reviewexec"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
	"github.com/FireController-FireDevOps/FireController/internal/strictjson"
)

type mergeGateConfig struct {
	publisher *mergegate.GitHubApp
	projects  []mergeGateProject
}

type mergeGateProject struct {
	project mergegate.Project
	gate    *mergegate.Reconciler
}

var mergeGateProjectID = regexp.MustCompile(`^project_[a-f0-9]{32}$`)
var mergeGateRepository = regexp.MustCompile(`^[A-Za-z0-9_-]+/[A-Za-z0-9_.-]+$`)

func loadMergeGateConfig(path, dataDir string) (mergeGateConfig, error) {
	if path == "" {
		return mergeGateConfig{}, nil
	}
	invalid := func() (mergeGateConfig, error) {
		return mergeGateConfig{}, core.Fail("configuration_invalid", "The private GitHub merge gate configuration, App key or revocation journal is invalid.", 500)
	}
	data, err := readMergeGateFile(path)
	if err != nil || strictjson.Validate(data) != nil {
		return invalid()
	}
	var file struct {
		AppID          int64  `json:"app_id"`
		InstallationID int64  `json:"installation_id"`
		PrivateKeyFile string `json:"private_key_file"`
		Projects       []struct {
			ID           string `json:"project_id"`
			Repository   string `json:"repository"`
			RepositoryID int64  `json:"repository_id"`
			Branch       string `json:"default_branch"`
			NativeChecks []struct {
				Context string `json:"context"`
				AppID   int64  `json:"app_id"`
			} `json:"native_checks"`
		} `json:"projects"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(&file) != nil || len(file.Projects) == 0 || len(file.Projects) > 4 {
		return invalid()
	}
	key, err := readMergeGateFile(file.PrivateKeyFile)
	if err != nil {
		return invalid()
	}
	defer clear(key)
	publisher, err := mergegate.NewGitHubApp(file.AppID, file.InstallationID, key, nil)
	if err != nil {
		return invalid()
	}
	config := mergeGateConfig{publisher: publisher}
	ids, repositories := map[string]bool{}, map[string]bool{}
	for _, p := range file.Projects {
		repo := strings.ToLower(p.Repository)
		if !mergeGateProjectID.MatchString(p.ID) || p.RepositoryID <= 0 || ids[p.ID] || repositories[repo] ||
			!mergeGateRepository.MatchString(p.Repository) || strings.HasSuffix(repo, "/.") || strings.HasSuffix(repo, "/..") ||
			p.Branch == "" || strings.TrimSpace(p.Branch) != p.Branch || len(p.Branch) > 255 ||
			len(p.NativeChecks) == 0 || len(p.NativeChecks) > 128 {
			return invalid()
		}
		ids[p.ID], repositories[repo] = true, true
		project := mergegate.Project{ID: p.ID, Repository: p.Repository, RepositoryID: p.RepositoryID, Branch: p.Branch}
		contexts := map[string]bool{}
		for _, check := range p.NativeChecks {
			label := strings.ToLower(check.Context)
			if label == "" || strings.TrimSpace(label) != label || strings.EqualFold(label, mergegate.CheckName) ||
				len(label) > 255 || contexts[label] || check.AppID < 0 {
				return invalid()
			}
			contexts[label] = true
			project.NativeChecks = append(project.NativeChecks, reviewprovider.RequiredCheck{Context: check.Context, AppID: check.AppID})
		}
		gate, err := mergegate.NewReconciler(filepath.Join(dataDir, "merge-gate-"+p.ID+".json"), p.RepositoryID)
		if err != nil {
			return invalid()
		}
		config.projects = append(config.projects, mergeGateProject{project, gate})
	}
	return config, nil
}

func readMergeGateFile(path string) ([]byte, error) {
	const limit = 64 << 10
	invalid := errors.New("merge gate file is not a private regular file")
	if !filepath.IsAbs(path) {
		return nil, invalid
	}
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() || before.Mode().Perm()&0077 != 0 || before.Size() > limit {
		return nil, invalid
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, invalid
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(before, opened) || opened.Mode().Perm()&0077 != 0 {
		return nil, invalid
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(data) > limit {
		return nil, invalid
	}
	return data, nil
}

func startMergeGate(ctx context.Context, config mergeGateConfig, execution *reviewexec.Engine, drivers map[string]reviewexec.Driver, stderr io.Writer) <-chan struct{} {
	if config.publisher == nil {
		return nil
	}
	lookup := func(id string) mergegate.Source {
		provider, ok := drivers[id].(sourceReaderProvider)
		if !ok {
			return nil
		}
		reader, _ := provider.SourceReader().(mergegate.Source)
		return reader
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		timer := time.NewTimer(0)
		defer timer.Stop()
		// A full proof pass runs every few minutes. Between passes a cheap
		// inventory sweep revokes approvals whose group changed, so a lower
		// slice does not keep a success for long after its stack top moves.
		const fullEvery, sweepEvery = 3 * time.Minute, 30 * time.Second
		var nextFull time.Time
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			full := !time.Now().Before(nextFull)
			for _, p := range config.projects {
				if ctx.Err() != nil {
					return
				}
				var err error
				if full {
					pass, cancel := context.WithTimeout(ctx, 2*time.Minute)
					err = p.gate.Reconcile(pass, execution, lookup, config.publisher, p.project)
					cancel()
				} else {
					pass, cancel := context.WithTimeout(ctx, time.Minute)
					err = p.gate.Sweep(pass, execution, lookup, config.publisher, p.project)
					cancel()
				}
				if err != nil && ctx.Err() == nil {
					diagnostic(stderr, "merge_gate_unavailable", "GitHub merge gate reconciliation was incomplete. Check configured project, provider access and GitHub signal state.")
				}
			}
			if full {
				nextFull = time.Now().Add(fullEvery)
			}
			timer.Reset(sweepEvery)
		}
	}()
	return done
}
