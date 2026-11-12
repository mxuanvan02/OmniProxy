package proxy

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"omniproxy/config"
	"omniproxy/logger"
	"time"
)

// Protobuf wire types
const (
	wireVarint          = 0
	wireFixed64         = 1
	wireLengthDelimited = 2
	wireFixed32         = 5
)

type protoField struct {
	number int
	wire   int
	value  []byte
	raw    []byte
}

func readVarint(data []byte, offset int) (uint64, int, error) {
	var val uint64
	var shift uint
	for offset < len(data) {
		b := data[offset]
		offset++
		val |= uint64(b&0x7F) << shift
		if (b & 0x80) == 0 {
			return val, offset, nil
		}
		shift += 7
		if shift >= 64 {
			return 0, offset, fmt.Errorf("varint overflow")
		}
	}
	return 0, offset, fmt.Errorf("truncated varint")
}

func encodeVarint(val uint64) []byte {
	var buf []byte
	for val >= 0x80 {
		buf = append(buf, byte(val|0x80))
		val >>= 7
	}
	buf = append(buf, byte(val))
	return buf
}

func parseProtoFields(data []byte) ([]protoField, error) {
	var fields []protoField
	offset := 0
	for offset < len(data) {
		start := offset
		tag, nextOffset, err := readVarint(data, offset)
		if err != nil {
			return nil, err
		}
		offset = nextOffset
		number := int(tag >> 3)
		wire := int(tag & 7)
		if number == 0 {
			return nil, fmt.Errorf("invalid proto field number 0")
		}

		var value []byte
		switch wire {
		case wireVarint:
			_, next, err := readVarint(data, offset)
			if err != nil {
				return nil, err
			}
			value = data[offset:next]
			offset = next
		case wireFixed64:
			if offset+8 > len(data) {
				return nil, fmt.Errorf("truncated fixed64")
			}
			value = data[offset : offset+8]
			offset += 8
		case wireLengthDelimited:
			length, next, err := readVarint(data, offset)
			if err != nil {
				return nil, err
			}
			offset = next
			end := offset + int(length)
			if end > len(data) {
				return nil, fmt.Errorf("truncated length-delimited field")
			}
			value = data[offset:end]
			offset = end
		case wireFixed32:
			if offset+4 > len(data) {
				return nil, fmt.Errorf("truncated fixed32")
			}
			value = data[offset : offset+4]
			offset += 4
		default:
			return nil, fmt.Errorf("unsupported wire type: %d", wire)
		}

		fields = append(fields, protoField{
			number: number,
			wire:   wire,
			value:  value,
			raw:    data[start:offset],
		})
	}
	return fields, nil
}

func encodeProtoString(fieldNumber int, val string) []byte {
	strBytes := []byte(val)
	tag := encodeVarint(uint64((fieldNumber << 3) | wireLengthDelimited))
	lenBytes := encodeVarint(uint64(len(strBytes)))
	res := make([]byte, 0, len(tag)+len(lenBytes)+len(strBytes))
	res = append(res, tag...)
	res = append(res, lenBytes...)
	res = append(res, strBytes...)
	return res
}

// InjectCustomModelsIntoGRPCWeb parses a gRPC-web binary frame and injects custom models into the protobuf stream.
func InjectCustomModelsIntoGRPCWeb(responseBuf []byte, customModels []config.CustomModelEntry) []byte {
	if len(responseBuf) < 5 || len(customModels) == 0 {
		return responseBuf
	}

	var enabledModels []config.CustomModelEntry
	for _, m := range customModels {
		if m.Enabled {
			enabledModels = append(enabledModels, m)
		}
	}
	if len(enabledModels) == 0 {
		return responseBuf
	}

	offset := 0
	var output []byte
	injected := false

	for offset < len(responseBuf) {
		if offset+5 > len(responseBuf) {
			output = append(output, responseBuf[offset:]...)
			break
		}

		flags := responseBuf[offset]
		length := binary.BigEndian.Uint32(responseBuf[offset+1 : offset+5])
		end := offset + 5 + int(length)
		if end > len(responseBuf) {
			output = append(output, responseBuf[offset:]...)
			break
		}

		body := responseBuf[offset+5 : end]

		// Flags == 0 indicates a standard gRPC data frame (not a trailer)
		if flags == 0 && !injected {
			fields, err := parseProtoFields(body)
			if err == nil {
				var tag int
				var sample []protoField
				found := false

				// Locate existing model messages to use as a cloning template
				for _, f := range fields {
					if f.wire != wireLengthDelimited {
						continue
					}
					nested, err := parseProtoFields(f.value)
					if err != nil {
						continue
					}
					for _, nf := range nested {
						if nf.number == 1 && nf.wire == wireLengthDelimited {
							if bytes.HasPrefix(nf.value, []byte("models/")) || bytes.Contains(nf.value, []byte("MODEL_")) {
								tag = f.number
								sample = nested
								found = true
								break
							}
						}
					}
					if found {
						break
					}
				}

				if found && len(sample) > 0 {
					newBody := append([]byte(nil), body...)
					for _, model := range enabledModels {
						idx := model.Index
						if idx <= 0 {
							idx = 400 + (len(model.DisplayName) % 200)
						}
						modelName := fmt.Sprintf("models/MODEL_PLACEHOLDER_M%d", idx)
						if bytes.Contains(newBody, []byte(modelName)) {
							continue
						}

						displayName := model.DisplayName
						if displayName == "" {
							displayName = model.ID
						}

						entry := encodeProtoString(1, modelName)
						entry = append(entry, encodeProtoString(2, displayName)...)

						// Copy attributes other than tag 1 (ID) and tag 2 (DisplayName) from sample
						for _, sf := range sample {
							if sf.number != 1 && sf.number != 2 {
								entry = append(entry, sf.raw...)
							}
						}

						fieldTag := encodeVarint(uint64((tag << 3) | wireLengthDelimited))
						fieldLen := encodeVarint(uint64(len(entry)))
						newBody = append(newBody, fieldTag...)
						newBody = append(newBody, fieldLen...)
						newBody = append(newBody, entry...)
					}

					// Write modified frame
					frameHeader := make([]byte, 5)
					frameHeader[0] = flags
					binary.BigEndian.PutUint32(frameHeader[1:5], uint32(len(newBody)))
					output = append(output, frameHeader...)
					output = append(output, newBody...)
					injected = true
					offset = end
					continue
				}
			}
		}

		// Frame not modified: copy unchanged
		output = append(output, responseBuf[offset:end]...)
		offset = end
	}

	return output
}

// handleGetAvailableModels handles LanguageServerService/GetAvailableModels gRPC-web interception.
func (h *Handler) handleGetAvailableModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	lsURL := r.URL.Query().Get("ls")
	if lsURL == "" {
		http.Error(w, "Missing 'ls' query parameter", http.StatusBadRequest)
		return
	}

	parsed, err := url.Parse(lsURL)
	if err != nil || (parsed.Hostname() != "127.0.0.1" && parsed.Hostname() != "localhost") {
		http.Error(w, "ls must be a local URL", http.StatusBadRequest)
		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "Failed to read request body", http.StatusBadRequest)
		return
	}

	client := &http.Client{Timeout: 30 * time.Second}
	req, err := http.NewRequestWithContext(r.Context(), "POST", lsURL, bytes.NewReader(body))
	if err != nil {
		http.Error(w, "Failed to create upstream request", http.StatusInternalServerError)
		return
	}

	req.Header.Set("Content-Type", "application/grpc-web+proto")
	req.Header.Set("x-grpc-web", "1")

	resp, err := client.Do(req)
	if err != nil {
		logger.Warnf("[gRPC-Web] Language Server probe failed: %v", err)
		http.Error(w, "Local language server unavailable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	respBuf, err := io.ReadAll(resp.Body)
	if err != nil {
		http.Error(w, "Failed to read language server response", http.StatusBadGateway)
		return
	}

	if resp.StatusCode == http.StatusOK {
		cfg := config.Get()
		var customModels []config.CustomModelEntry
		if cfg != nil {
			customModels = cfg.CustomModels
		}
		if len(customModels) == 0 {
			// Provide default Chinese frontier models if none configured
			customModels = []config.CustomModelEntry{
				{ID: "qwen3.8-max", DisplayName: "Qwen 3.8 Max (OmniProxy)", Enabled: true, Index: 606},
				{ID: "MiniMax-M3", DisplayName: "MiniMax M3 (OmniProxy)", Enabled: true, Index: 407},
				{ID: "deepseek-v4.1-flash-1017", DisplayName: "DeepSeek V4.1 (OmniProxy)", Enabled: true, Index: 508},
				{ID: "glm-5.3-flash-max", DisplayName: "GLM 5.3 Flash Max (OmniProxy)", Enabled: true, Index: 309},
			}
		}
		respBuf = InjectCustomModelsIntoGRPCWeb(respBuf, customModels)
	}

	for k, vv := range resp.Header {
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	w.Header().Set("Content-Type", "application/grpc-web+proto")
	w.WriteHeader(resp.StatusCode)
	w.Write(respBuf)
}
