# Golden test data for the Anthropic protocol conversion

The `*.in.*` files are hand-written following the public OpenAI and Anthropic API documentation
(they are NOT recordings of real API traffic; no paid API is ever called). The `*.golden.*` files are the expected
conversion output. After an intentional change to the converter, regenerate them with

    go test ./internal/providers -run Golden -update

and review the diff by hand before committing.
