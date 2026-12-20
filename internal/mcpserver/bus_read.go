package mcpserver

import (
	"context"
	"encoding/json"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// SplitBusRead keeps receipt metadata off the conversation surface. Call the
// returned confirmation only after successfully writing the full result.
func SplitBusRead(raw []byte, backend DelegateBackend) ([]byte, func(context.Context) error, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, nil, err
	}
	encoded, ok := fields["input_receipts"]
	if !ok {
		return raw, nil, nil
	}
	var receipts []protocol.BusInputReceipt
	if err := json.Unmarshal(encoded, &receipts); err != nil {
		return nil, nil, err
	}
	delete(fields, "input_receipts")
	body, err := json.Marshal(fields)
	if err != nil || len(receipts) == 0 {
		return body, nil, err
	}
	return body, func(ctx context.Context) error {
		_, err := backend.CallDelegate(ctx, "bus-read", map[string]any{"ack": receipts})
		return err
	}, nil
}
