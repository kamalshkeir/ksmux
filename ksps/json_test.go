package ksps

import (
	"testing"
)

func TestMarshalKSMUXEscapesAllStringFields(t *testing.T) {
	in := WsMessage{
		Action: "pub\"\\\n\t",
		Topic:  "room\"1\r\n",
		From:   "user\\a\x01",
		To:     "target\"b",
		ID:     "id\n1",
		Error:  "bad \"input\" \\\nline2",
		AckID:  "ack\"9",
		Data:   map[string]any{"msg": "hi \"all\"\n\\"},
		Status: map[string]bool{"node\"1": true},
		Responses: map[string]AckResponse{
			"cli\"1": {
				AckID:    "a\"1",
				ClientID: "c\\1",
				Success:  false,
				Error:    "err\n\"x\"",
			},
		},
	}

	raw, err := in.MarshalKSMUX()
	if err != nil {
		t.Fatalf("MarshalKSMUX failed: %v", err)
	}

	var out WsMessage
	if err := out.UnmarshalKSMUX(raw); err != nil {
		t.Fatalf("UnmarshalKSMUX failed on %s: %v", raw, err)
	}

	if out.Action != in.Action || out.Topic != in.Topic || out.From != in.From ||
		out.To != in.To || out.ID != in.ID || out.Error != in.Error || out.AckID != in.AckID {
		t.Fatalf("top-level mismatch:\n got=%+v\nwant=%+v", out, in)
	}
	if !out.Status["node\"1"] {
		t.Fatalf("status key mismatch: %+v", out.Status)
	}
	resp, ok := out.Responses["cli\"1"]
	if !ok || resp.AckID != "a\"1" || resp.ClientID != "c\\1" || resp.Error != "err\n\"x\"" {
		t.Fatalf("responses mismatch: %+v", out.Responses)
	}
}
