package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// launchRequest starts a new chat on the shared Codex app-server, so a new
// worker needs no hand-made chat or paste. See tools/wake/README.md.
type launchRequest struct {
	Cwd     string // folder the chat works in; the Codex app groups chats by it
	Model   string // optional; empty keeps the user's default model
	Effort  string // optional reasoning effort; empty keeps the default
	Name    string // chat title shown in the app
	Message string // first message, run at once as the chat's first turn
}

// launchCodex creates the chat with its settings fixed at thread start, names
// it, starts its first turn with no per-turn overrides (those would stick for
// later turns) and returns the thread ID once that turn is running. The
// app-server keeps running the turn after this client disconnects.
func launchCodex(ctx context.Context, socket string, req launchRequest) (string, error) {
	if !filepath.IsAbs(req.Cwd) || strings.TrimSpace(req.Message) == "" || strings.TrimSpace(req.Name) == "" {
		return "", errors.New("launch needs an absolute -cwd, a -name and a first message")
	}
	if info, err := os.Stat(req.Cwd); err != nil || !info.IsDir() {
		return "", fmt.Errorf("launch folder %s is not a directory", req.Cwd)
	}
	if _, err := os.Stat(socket); err != nil {
		return "", fmt.Errorf("no shared Codex app-server at %s (codex app-server daemon)", socket)
	}
	rpc, err := dialAppServer(ctx, socket)
	if err != nil {
		return "", err
	}
	defer rpc.Close()
	params := map[string]any{"cwd": req.Cwd, "threadSource": "user"}
	if req.Model != "" {
		params["model"] = req.Model
	}
	if req.Effort != "" {
		params["config"] = map[string]any{"model_reasoning_effort": req.Effort}
	}
	var started struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	if err := rpc.call("thread/start", params, &started); err != nil {
		return "", err
	}
	thread := started.Thread.ID
	if thread == "" {
		return "", errors.New("thread/start returned no thread")
	}
	if err := rpc.call("thread/name/set", map[string]any{"threadId": thread, "name": req.Name}, nil); err != nil {
		return thread, err
	}
	var turn struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	input := []map[string]any{{"type": "text", "text": req.Message}}
	if err := rpc.call("turn/start", map[string]any{"threadId": thread, "input": input}, &turn); err != nil {
		return thread, err
	}
	return thread, nil
}

func runLaunch(cwd, model, effort, name, messageFile string) int {
	data, err := os.ReadFile(messageFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "launch: %v\n", err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	thread, err := launchCodex(ctx, codexControlSocket(), launchRequest{Cwd: cwd, Model: model, Effort: effort, Name: name, Message: string(data)})
	out, _ := json.Marshal(map[string]any{"thread_id": thread, "name": name, "cwd": cwd, "model": model, "effort": effort, "started": err == nil})
	fmt.Println(string(out))
	if err != nil {
		fmt.Fprintf(os.Stderr, "launch: %v\n", err)
		return 1
	}
	return 0
}
