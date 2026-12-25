// Command mistral runs an agent using MISTRAL_API_KEY. Set MISTRAL_MODEL
// to override the default mistral-small-latest alias.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/abubakarsiddik31/golem"
	"github.com/abubakarsiddik31/golem/providers/mistral"
	"github.com/abubakarsiddik31/golem/providers/openai"
)

func main() {
	apiKey := os.Getenv("MISTRAL_API_KEY")
	if apiKey == "" {
		fmt.Println("Set MISTRAL_API_KEY (and optionally MISTRAL_MODEL) to run this example.")
		return
	}
	modelName := os.Getenv("MISTRAL_MODEL")
	if modelName == "" {
		modelName = mistral.ModelSmallLatest
	}

	client, err := mistral.New(openai.Config{APIKey: apiKey, Model: modelName})
	if err != nil {
		fmt.Println("mistral.New:", err)
		return
	}

	agent, err := golem.New[struct{}, string](
		client,
		golem.DecodeText(),
		golem.WithInstructionsFunc[struct{}, string](func(context.Context, golem.RunContext[struct{}]) string {
			return "Answer in one sentence."
		}),
	)
	if err != nil {
		fmt.Println("golem.New:", err)
		return
	}

	result, err := agent.Run(context.Background(), golem.RunContext[struct{}]{},
		"Why do leaves change color in autumn?")
	if err != nil {
		fmt.Println("Run:", err)
		return
	}
	fmt.Println(result.Output)
}
