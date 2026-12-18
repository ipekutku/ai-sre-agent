package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/ipekutku/ai-sre-agent/internal/evaluation"
	"github.com/ipekutku/ai-sre-agent/internal/llm/anthropic"
	"github.com/ipekutku/ai-sre-agent/internal/tools"
)

func suiteMetadata(o options, ids []string) evaluation.Metadata {
	agent := o.agentConfig()
	provider := o.llmConfig()
	toolOptions := o.toolOptions()
	metadata := evaluation.Metadata{
		StartedAt: time.Now().UTC(), RunsPerScenario: o.runs,
		ConfiguredModel: provider.Model, Effort: provider.Effort,
		MaxLLMRequests: agent.MaxLLMRequests, MaxToolCalls: agent.MaxToolCalls, MaxDuration: agent.MaxDuration.String(),
		Baseline: o.baseline.String(), RPS: o.rps, Reset: o.reset, Cooldown: o.effectiveCooldown().String(),
		LLMMaxTokens: provider.MaxTokens, LLMMaxRetries: provider.MaxRetries, LLMAttemptTimeout: provider.RequestTimeout.String(),
		LLMPreflightTimeout: preflightTimeout.String(), ToolCallTimeout: toolOptions.CallTimeout.String(),
		ToolMaxOutputBytes: toolOptions.MaxOutputBytes, HTTPTimeout: runnerHTTPClient().Timeout.String(),
		HealthTimeout: tools.HealthProbeTimeout.String(),
	}
	if metadata.ConfiguredModel == "" {
		metadata.ConfiguredModel = anthropic.DefaultModel
	}
	if metadata.Effort == "" {
		metadata.Effort = anthropic.DefaultEffort
	}
	for _, id := range ids {
		metadata.Scenarios = append(metadata.Scenarios, evaluation.ScenarioMetadata{ID: id})
	}
	return metadata
}

// captureGit is best effort because a binary may be built without VCS info
// and run outside a checkout.
func captureGit(ctx context.Context, metadata *evaluation.Metadata) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			switch setting.Key {
			case "vcs.revision":
				metadata.GitSHA = setting.Value
			case "vcs.modified":
				dirty := setting.Value == "true"
				metadata.GitDirty = &dirty
			}
		}
	}
	// go run does not stamp VCS info. Use the checkout from which it runs.
	if metadata.GitSHA == "" {
		if sha, err := metadataCommand(ctx, "git", "rev-parse", "HEAD"); err == nil {
			metadata.GitSHA = strings.TrimSpace(string(sha))
			if status, err := metadataCommand(ctx, "git", "status", "--porcelain", "--untracked-files=normal"); err == nil {
				dirty := len(status) > 0
				metadata.GitDirty = &dirty
			}
		}
	}
}

func composeBackendImages(ctx context.Context, file string) map[string]evaluation.BackendImage {
	images := map[string]evaluation.BackendImage{}
	data, err := os.ReadFile(file)
	if err != nil {
		return images
	}
	var compose struct {
		Services map[string]struct {
			Image string `yaml:"image"`
		} `yaml:"services"`
	}
	if yaml.Unmarshal(data, &compose) != nil {
		return images
	}

	backends := []string{"prometheus", "tempo", "loki"}
	for _, name := range backends {
		if ref := compose.Services[name].Image; ref != "" {
			images[name] = evaluation.BackendImage{Reference: ref}
		}
	}

	// Inspect the images on this project's containers. A tag may point to a
	// different local image than the one the running container actually uses.
	for _, name := range backends {
		ids, err := metadataCommand(ctx, "docker", "compose", "-f", file, "images", "-q", name)
		if err != nil {
			continue
		}
		var digests []string
		for _, id := range strings.Fields(string(ids)) {
			data, err := metadataCommand(ctx, "docker", "image", "inspect", "--format", "{{json .RepoDigests}}", "--", id)
			if err == nil {
				var listed []string
				if json.Unmarshal(data, &listed) == nil {
					digests = append(digests, listed...)
				}
			}
		}
		slices.Sort(digests)
		if image, ok := images[name]; ok {
			image.Digests = slices.Compact(digests)
			images[name] = image
		}
	}
	return images
}

func metadataCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	// Bound shutdown even when a child process (such as the Compose plugin)
	// still holds the output pipe after the command has been cancelled.
	cmd.WaitDelay = time.Second
	return cmd.Output()
}
