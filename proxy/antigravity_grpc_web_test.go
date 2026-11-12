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
