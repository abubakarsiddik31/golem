package golem

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/abubakarsiddik31/golem/model"
)

// DecodeText returns an OutputDecoder that takes the final response's
// message content as the agent's string output, verbatim: no trimming and
// no validation, so empty content is a valid result. Use it for free-form
// answers; use DecodeJSON when the output must have a shape, or DecodeFunc
// to validate the text yourself.
func DecodeText() OutputDecoder[string] {
	return DecodeFunc[string](func(_ context.Context, response model.Response) (string, error) {
		return response.Message.Content, nil
	})
}

// DecodeJSON returns an OutputDecoder that decodes the final response's
// message content as JSON into Output. Content that is not valid JSON for
// Output is rejected as *model.ModelRetry — a correctable rejection — so
// with an output retry budget configured the run asks the model to fix
// the response instead of failing. Pair it with WithOutputSchema so the
// model is told the expected shape up front.
func DecodeJSON[Output any]() OutputDecoder[Output] {
	return DecodeFunc[Output](func(_ context.Context, response model.Response) (Output, error) {
		var output Output
		if err := json.Unmarshal([]byte(response.Message.Content), &output); err != nil {
			return output, &model.ModelRetry{
				Err: fmt.Errorf("response content is not valid JSON for %T: %w", output, err),
			}
		}
		return output, nil
	})
}
