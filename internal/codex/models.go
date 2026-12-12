package codex

// Model is an OpenAI model a workspace can run Codex with.
type Model struct {
	// ID is the identifier passed to `codex exec --model`.
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Models are the models offered when creating a Codex workspace, most
// capable first: the ones OpenAI recommends for Codex with ChatGPT sign-in
// (https://developers.openai.com/codex/models). Which ones a subscription
// may use depends on its plan. Their IDs must not collide with Claude's:
// a model ID alone tells which agent runs it.
var Models = []Model{
	{ID: "gpt-6.3-astra", Name: "GPT-6.3 Astra"},
	{ID: "gpt-6.2-sol", Name: "GPT-6.2 Sol"},
	{ID: "gpt-6.1-terra", Name: "GPT-6.1 Terra"},
	{ID: "gpt-6-luna", Name: "GPT-6 Luna"},
}

// DefaultModel is the model a Codex workspace runs unless another is
// chosen: OpenAI's recommendation for everyday coding.
const DefaultModel = "gpt-6.2-sol"

// KnownModel reports whether id is one of Models.
func KnownModel(id string) bool {
	for _, m := range Models {
		if m.ID == id {
			return true
		}
	}
	return false
}
