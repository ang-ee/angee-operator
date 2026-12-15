package proccompose

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ang-ee/angee-operator/internal/runtime"
)

type updateResult int

const (
	updateUnchanged updateResult = iota
	updatePosted
	updateRelaunched // Already observed. Never start or restart a second time.
)

// postMutation budgets for stopping the old definitions before installing
// their replacements. A lost reply normally leaves time to observe the result.
func (b Backend) postMutation(ctx context.Context, target runtime.Target, path, name string, before *processListEntry, graceSeconds int, config any) (updateResult, error) {
	payload, err := json.Marshal(config)
	if err != nil {
		return updateUnchanged, err
	}
	postCtx, cancel := context.WithTimeout(ctx, time.Duration(graceSeconds)*time.Second+15*time.Second)
	defer cancel()
	url := "http://127.0.0.1:" + strconv.Itoa(target.ControlPort) + path
	req, err := http.NewRequestWithContext(postCtx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return updateUnchanged, err
	}
	req.Header.Set("Content-Type", "application/json")
	setProcessToken(req, target.Root, target.EnvFile)
	client := http.Client{
		Transport: controlPlaneClient.Transport,
		// A 307 or 308 would otherwise submit the same mutation twice.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		checkCtx := postCtx
		if postCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
			// The POST exhausted its own budget. Allow only state reads
			// in this extra window, still bounded by the caller.
			var stop context.CancelFunc
			checkCtx, stop = context.WithTimeout(ctx, 10*time.Second)
			defer stop()
		}
		return b.reconcileMutation(checkCtx, target, name, before, path == "/project", err)
	}
	defer resp.Body.Close()
	// UpdateProject returns 207 with a per-process status map on partial
	// failure. Do not proceed to activation in that case.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || (path == "/project" && resp.StatusCode == http.StatusMultiStatus) {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		message := fmt.Sprintf("POST %s for %s: %s", path, name, resp.Status)
		if detail := strings.TrimSpace(string(body)); detail != "" {
			message += ": " + detail
		}
		if path == "/process" && before != nil && processMissing(resp.StatusCode, body) {
			return updateUnchanged, fmt.Errorf("%s: %w", message, &runtime.ProcessNotLoadedError{Name: name, ControlPort: target.ControlPort, Replacing: true})
		}
		return updateUnchanged, errors.New(message)
	}
	return updatePosted, nil
}

// A transport error does not tell us whether the supervisor applied a POST.
// Only a new incarnation (or the newly registered disabled placeholder) proves
// success. An old terminal process could still have its old command, so do
// not run it or repeat the mutation.
func (b Backend) reconcileMutation(ctx context.Context, target runtime.Target, name string, before *processListEntry, registering bool, cause error) (updateResult, error) {
	ticker := time.NewTicker(supervisorPollInterval)
	defer ticker.Stop()
	for {
		after, err := b.processState(ctx, target, name)
		if err == nil && after != nil {
			if registering && strings.EqualFold(after.Status, "Disabled") {
				return updatePosted, nil
			}
			if !registering && !strings.EqualFold(after.Status, "Terminating") && processRelaunched(before, after) {
				return updateRelaunched, nil
			}
			if alreadyStopped(after) {
				return updateUnchanged, fmt.Errorf("cannot confirm update of %s (process is %s): %w", name, after.Status, cause)
			}
		}
		select {
		case <-ctx.Done():
			return updateUnchanged, fmt.Errorf("cannot confirm update of %s after %v: %w", name, cause, ctx.Err())
		case <-ticker.C:
		}
	}
}
