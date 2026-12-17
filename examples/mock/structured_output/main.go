// Package main demonstrates key-free structured output with the mock provider.
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/providers/mockllm"
)

// BuildSummary is the typed shape the agent should return.
type BuildSummary struct {
	ProjectName  string `json:"project_name"`
	ChecksPassed int    `json:"checks_passed"`
}

func main() {
	bot, err := agent.New(agent.Config{
		Name:  "build-summary",
		Model: mockllm.New(`{"project_name":"demo","checks_passed":3}`),
	})
	if err != nil {
		log.Fatalf("failed to create agent: %v", err)
	}

	summary, _, err := agent.GenerateStructured[BuildSummary](
		context.Background(), bot, "Summarize the demo build.",
	)
	if err != nil {
		log.Fatalf("failed to generate a build summary: %v", err)
	}

	fmt.Printf("%s: %d checks passed\n", summary.ProjectName, summary.ChecksPassed)
}
