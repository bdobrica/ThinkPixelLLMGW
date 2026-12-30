package responses

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
)

// IDGenerator generates independently scoped, collision-resistant public IDs.
type IDGenerator struct {
	Reader io.Reader
}

func (g IDGenerator) NewResponseID() (string, error) { return g.newID("resp_", 24) }
func (g IDGenerator) NewItemID() (string, error)     { return g.newID("item_", 24) }
func (g IDGenerator) NewItemIDForType(itemType string) (string, error) {
	switch itemType {
	case "message":
		return g.newID("msg_", 24)
	case "reasoning":
		return g.newID("rs_", 24)
	case "function_call":
		return g.newID("fc_", 24)
	case "custom_tool_call":
		return g.newID("ctc_", 24)
	case "function_call_output":
		return g.newID("fco_", 24)
	case "custom_tool_call_output":
		return g.newID("ctco_", 24)
	case "additional_tools":
		return g.newID("at_", 24)
	default:
		return g.NewItemID()
	}
}
func (g IDGenerator) NewCallID() (string, error) { return g.newID("call_", 24) }
func (g IDGenerator) NewToolExecutionID() (string, error) {
	return g.newID("toolx_", 24)
}

func (g IDGenerator) newID(prefix string, bytes int) (string, error) {
	reader := g.Reader
	if reader == nil {
		reader = rand.Reader
	}
	value := make([]byte, bytes)
	if _, err := io.ReadFull(reader, value); err != nil {
		return "", fmt.Errorf("generate %s ID: %w", prefix, err)
	}
	return prefix + hex.EncodeToString(value), nil
}
