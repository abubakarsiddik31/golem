// Command output-check shows a completion check: after the model answers,
// golem.WithOutputCheck verifies the claim against the application's own
// state and, when it does not hold, sends the reason back so the model
// corrects itself. The scripted model first cites a record that does not
// exist, then a real one. Offline: no network, no credentials.
package main

import (
	"context"
	"fmt"

	"github.com/abubakarsiddik31/golem"
	"github.com/abubakarsiddik31/golem/model"
	"github.com/abubakarsiddik31/golem/testmodel"
)

// deps is the application state the check reads — the same typed
// dependencies tools receive.
type deps struct{ Records map[string]bool }

func main() {
	answer := func(text string) model.Response {
		return model.Response{Message: model.Message{Role: model.RoleAssistant, Content: text}}
	}
	client := testmodel.New().Respond(answer("order-999"), answer("order-42"))

	agent, err := golem.New[deps, string](client, golem.DecodeText(),
		golem.WithOutputCheck[deps, string](func(_ context.Context, rc golem.RunContext[deps], output string) error {
			if rc.Deps.Records[output] {
				return nil
			}
			// A ModelRetry sends the reason back to the model.
			return &model.ModelRetry{Err: fmt.Errorf("%q does not exist; cite an order that does", output)}
		}),
		// Retries are opt-in; allow one correction round.
		golem.WithOutputRetries[deps, string](1),
	)
	if err != nil {
		fmt.Println("golem.New:", err)
		return
	}

	result, err := agent.Run(context.Background(),
		golem.RunContext[deps]{Deps: deps{Records: map[string]bool{"order-42": true}}},
		"which order is the customer asking about?",
		golem.WithRunObserver(func(event golem.RunEvent) {
			if event.Kind == golem.EventOutputRejected {
				fmt.Println("check rejected the answer:", event.Err)
			}
		}))
	if err != nil {
		fmt.Println("Run:", err)
		return
	}
	fmt.Printf("accepted: %s (after %d model requests)\n", result.Output, result.Requests)
}
