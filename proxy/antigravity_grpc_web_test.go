package proxy

import (
	"bytes"
	"encoding/binary"
	"omniproxy/config"
	"testing"
)

func TestInjectCustomModelsIntoGRPCWeb(t *testing.T) {
	// Create a synthetic Protobuf message representing a GetAvailableModels response
	// Field 1: Model message (repeated)
	// Inside Model message:
	//   Tag 1: string "models/gemini-3.8-flash"
	//   Tag 2: string "Gemini 3.8 Flash"
	//   Tag 3: string "Google Gemini Flash Model"
	modelEntry := encodeProtoString(1, "models/gemini-3.8-flash")
	modelEntry = append(modelEntry, encodeProtoString(2, "Gemini 3.8 Flash")...)
	modelEntry = append(modelEntry, encodeProtoString(3, "Google Gemini Flash Model")...)

	tag1 := encodeVarint(uint64((1 << 3) | wireLengthDelimited))
	len1 := encodeVarint(uint64(len(modelEntry)))
	var protoBody []byte
	protoBody = append(protoBody, tag1...)
	protoBody = append(protoBody, len1...)
	protoBody = append(protoBody, modelEntry...)

	// Wrap in gRPC-web frame: 1-byte flag (0) + 4-byte length + payload
	frameHeader := make([]byte, 5)
	frameHeader[0] = 0 // data frame
	binary.BigEndian.PutUint32(frameHeader[1:5], uint32(len(protoBody)))

	var grpcWebBuf []byte
	grpcWebBuf = append(grpcWebBuf, frameHeader...)
	grpcWebBuf = append(grpcWebBuf, protoBody...)

	customModels := []config.CustomModelEntry{
		{ID: "qwen3.8-max", DisplayName: "Qwen 3.8 Max (OmniProxy)", Enabled: true, Index: 606},
		{ID: "MiniMax-M3", DisplayName: "MiniMax M3 (OmniProxy)", Enabled: true, Index: 407},
	}

	modified := InjectCustomModelsIntoGRPCWeb(grpcWebBuf, customModels)
	if len(modified) <= len(grpcWebBuf) {
		t.Fatalf("expected modified buffer to be longer than original, got len=%d vs %d", len(modified), len(grpcWebBuf))
	}

	// Verify that custom models were injected
	if !bytes.Contains(modified, []byte("models/MODEL_PLACEHOLDER_M606")) {
		t.Fatalf("expected M606 in modified protobuf stream")
	}
	if !bytes.Contains(modified, []byte("Qwen 3.8 Max (OmniProxy)")) {
		t.Fatalf("expected display name in modified protobuf stream")
	}
	if !bytes.Contains(modified, []byte("models/MODEL_PLACEHOLDER_M407")) {
		t.Fatalf("expected M407 in modified protobuf stream")
	}

	// Verify gRPC-web frame header length updated correctly
	newLength := binary.BigEndian.Uint32(modified[1:5])
	if int(newLength) != len(modified)-5 {
		t.Fatalf("expected frame length %d, got %d", len(modified)-5, newLength)
	}
}

// TestInjectIntoEmptyResponseSynthesisesModels pins the case that produced the
// "No Models Available" dropdown. With no Google entitlement the language server
// answers GetAvailableModels with an EMPTY body (observed: HTTP 200, size 0), so
// the clone-a-template injector had nothing to copy and emitted nothing.
func TestInjectIntoEmptyResponseSynthesisesModels(t *testing.T) {
	customModels := []config.CustomModelEntry{
		{ID: "qwen4-max", Target: "qwen4-max", DisplayName: "Qwen 4 Max (OmniProxy)", Enabled: true},
		{ID: "kimi-k3.1-pro", Target: "kimi-k3.1-pro", DisplayName: "Kimi K3.1 Pro (OmniProxy)", Enabled: true, Index: 1},
	}

	for _, tc := range []struct {
		name string
		in   []byte
	}{
		{"completely empty body", nil},
		{"zero-length data frame", []byte{0, 0, 0, 0, 0}},
		{"empty message body in a frame", []byte{0, 0, 0, 0, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := InjectCustomModelsIntoGRPCWeb(tc.in, customModels)
			if len(out) < 5 {
				t.Fatalf("expected a gRPC-web frame, got %d bytes", len(out))
			}
			if !bytes.Contains(out, []byte("Qwen 4 Max (OmniProxy)")) {
				t.Fatalf("expected display name synthesised into output")
			}
			if !bytes.Contains(out, []byte("models/MODEL_PLACEHOLDER_M")) {
				t.Fatalf("expected resource-name key synthesised into output")
			}
			// The frame header must describe the body that follows it.
			bodyLen := int(binary.BigEndian.Uint32(out[1:5]))
			if 5+bodyLen > len(out) {
				t.Fatalf("frame header claims %d body bytes but only %d remain", bodyLen, len(out)-5)
			}
		})
	}
}

// TestInjectSkipsDisabledModels pins that a disabled entry never reaches the IDE.
func TestInjectSkipsDisabledModels(t *testing.T) {
	models := []config.CustomModelEntry{
		{ID: "off", DisplayName: "Disabled Model", Enabled: false},
		{ID: "on", DisplayName: "Enabled Model", Enabled: true, Index: 5},
	}
	out := InjectCustomModelsIntoGRPCWeb(nil, models)
	if bytes.Contains(out, []byte("Disabled Model")) {
		t.Fatalf("disabled model leaked into the response")
	}
	if !bytes.Contains(out, []byte("Enabled Model")) {
		t.Fatalf("enabled model missing from the response")
	}
}

// TestInjectLeavesResponseUntouchedWithoutModels pins the no-op contract.
func TestInjectLeavesResponseUntouchedWithoutModels(t *testing.T) {
	in := []byte{0, 0, 0, 0, 3, 0x0a, 0x01, 0x41}
	out := InjectCustomModelsIntoGRPCWeb(in, nil)
	if !bytes.Equal(in, out) {
		t.Fatalf("expected the response to pass through unchanged")
	}
}
