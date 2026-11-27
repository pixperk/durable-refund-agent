package llm

import "encoding/json"

const (
	RoleSystem    = "system"
	RoleUser      = "user"
	RoleAssistant = "assistant"
	RoleTool      = "tool"
)

type Message struct {
	Role string `json:"role"`
	// Content is omitted when empty, which is correct for an assistant message
	// that only carries tool calls. A tool result must therefore never be the
	// empty string — return "{}" rather than "".
	Content string `json:"content,omitempty"`

	// assistant messages only
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`

	// tool result messages only
	ToolCallID string `json:"tool_call_id,omitempty"`
	Name       string `json:"name,omitempty"`
}

func System(content string) Message { return Message{Role: RoleSystem, Content: content} }
func User(content string) Message   { return Message{Role: RoleUser, Content: content} }

// ToolResult is the reply to one tool call. ToolCallID is what ties it back to
// the call the model made; without it the model cannot match them up.
func ToolResult(callID, name, content string) Message {
	return Message{Role: RoleTool, ToolCallID: callID, Name: name, Content: content}
}

type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"` // always "function"
	Function FunctionCall `json:"function"`
}

type FunctionCall struct {
	Name string `json:"name"`
	// Arguments is a JSON document encoded as a *string*, which is how both
	// OpenAI and Groq send it. Unmarshal it; do not try to read it directly.
	Arguments string `json:"arguments"`
}

// ToolDef is a tool as offered to the model. These three fields are everything
// the model will ever know about it, so Description is not decoration.
type ToolDef struct {
	Type     string      `json:"type"` // always "function"
	Function FunctionDef `json:"function"`
}

type FunctionDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"` // JSON Schema
}

type ChatRequest struct {
	Model    string    `json:"model"`
	Messages []Message `json:"messages"`
	Tools    []ToolDef `json:"tools,omitempty"`
	// Temperature is a pointer because 0 and "unset" are different things to
	// the API, and 0 is what you want when you care about reproducibility.
	Temperature *float64 `json:"temperature,omitempty"`
}

type ChatResponse struct {
	ID      string   `json:"id"`
	Model   string   `json:"model"`
	Choices []Choice `json:"choices"`
}

type Choice struct {
	Index        int     `json:"index"`
	Message      Message `json:"message"`
	FinishReason string  `json:"finish_reason"`
}

// Reply returns the assistant's message. A response with no choices is not an
// error at the HTTP level, so the caller has to be told about it some other way.
func (r ChatResponse) Reply() (Message, bool) {
	if len(r.Choices) == 0 {
		return Message{}, false
	}
	return r.Choices[0].Message, true
}
