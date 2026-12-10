package proxy

import (
	"bytes"
	"crypto/tls"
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

// encodeProtoMessage wraps pre-encoded fields as a length-delimited submessage.
func encodeProtoMessage(fieldNumber int, body []byte) []byte {
	tag := encodeVarint(uint64((fieldNumber << 3) | wireLengthDelimited))
	lenBytes := encodeVarint(uint64(len(body)))
	res := make([]byte, 0, len(tag)+len(lenBytes)+len(body))
	res = append(res, tag...)
	res = append(res, lenBytes...)
	res = append(res, body...)
	return res
}

// grpcWebFrame wraps a protobuf body in a gRPC-web data frame (flags 0).
func grpcWebFrame(body []byte) []byte {
	header := make([]byte, 5)
	header[0] = 0
	binary.BigEndian.PutUint32(header[1:5], uint32(len(body)))
	return append(header, body...)
}

// grpcWebTrailerFrame builds the trailer frame that carries grpc-status.
//
// A gRPC-web response is only complete once the client sees a trailer with
// grpc-status. When we synthesise a body from scratch there is no upstream
// trailer to copy, so one has to be produced explicitly or the client waits.
func grpcWebTrailerFrame() []byte {
	body := encodeProtoString(1, "0") // 1 = grpc-status
	body = append(body, encodeProtoString(11, "grpc-status: 0\r\n")...)
	header := make([]byte, 5)
	header[0] = 0x80 // trailer flag
	binary.BigEndian.PutUint32(header[1:5], uint32(len(body)))
	return append(header, body...)
}

// buildAvailableModelsResponse synthesises a FetchAvailableModelsResponse body.
//
// Shape, read out of the language_server binary's descriptor:
//
//	message FetchAvailableModelsResponse {
//	  map<string, ModelDetails> models = 1;   // entry {1: key, 2: value}
//	}
//	message ModelDetails { string display_name = 1; ... }
//
// This exists because the language server answers GetAvailableModels with an
// EMPTY list whenever it has no Google entitlement — there is then no model
// entry to clone as a template, which is why the previous injector left the
// dropdown showing "No Models Available".
func buildAvailableModelsResponse(models []config.CustomModelEntry) []byte {
	var body []byte
	for i, m := range models {
		if !m.Enabled {
			continue
		}
		// The id must match the one the JSON catalog advertises, otherwise the
		// IDE registers one placeholder and the chat request comes back with a
		// different one that no resolver recognises.
		idx := agiPlaceholderIndex(m, i)
		name := agiVisibleModelLabel(m.DisplayName, m.Target)
		// ModelsEntry { 1: key (resource name), 2: ModelDetails{1: displayName} }
		details := encodeProtoString(1, name)
		entry := encodeProtoString(1, agiPlaceholderResourceName(idx))
		entry = append(entry, encodeProtoMessage(2, details)...)
		body = append(body, encodeProtoMessage(1, entry)...)
	}
	return body
}

// InjectCustomModelsIntoGRPCWeb parses a gRPC-web binary frame and injects custom models into the protobuf stream.
//
// Two paths:
//   - The upstream frame carries at least one model: clone its shape so the
//     injected entries keep every attribute the client expects.
//   - The upstream frame is empty or model-less (no Google entitlement): build a
//     complete response from scratch plus a trailer, because there is no template.
func InjectCustomModelsIntoGRPCWeb(responseBuf []byte, customModels []config.CustomModelEntry) []byte {
	var enabledModels []config.CustomModelEntry
	for _, m := range customModels {
		if m.Enabled {
			enabledModels = append(enabledModels, m)
		}
	}
	if len(enabledModels) == 0 {
		return responseBuf
	}

	// Case 1: no usable upstream body -> synthesise the whole response.
	if len(responseBuf) < 5 {
		body := buildAvailableModelsResponse(enabledModels)
		if len(body) == 0 {
			return responseBuf
		}
		out := grpcWebFrame(body)
		return append(out, grpcWebTrailerFrame()...)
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

				newBody := append([]byte(nil), body...)
				if !found {
					// No template: the upstream list is empty, so append complete
					// entries built from the descriptor instead of nothing.
					synth := buildAvailableModelsResponse(enabledModels)
					if len(synth) > 0 {
						newBody = append(newBody, synth...)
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

				if found && len(sample) > 0 {
					for i, model := range enabledModels {
						// Same id the JSON catalog advertises: the IDE registers
						// the placeholder from this gRPC list but sends chat
						// requests using the catalog's id, so the two must agree.
						idx := agiPlaceholderIndex(model, i)
						modelName := agiPlaceholderResourceName(idx)
						if bytes.Contains(newBody, []byte(modelName)) {
							continue
						}

						displayName := agiVisibleModelLabel(model.DisplayName, model.Target)

						entry := encodeProtoString(1, modelName)
						// Field 2 is a ModelDetails message whose field 1 is the
						// display name. Writing a bare string here produced a
						// malformed entry (the name arrived prefixed with a
						// stray length byte) and the IDE dropped it.
						entry = append(entry, encodeProtoMessage(2, encodeProtoString(1, displayName))...)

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
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	lsURL := r.URL.Query().Get("ls")
	logger.Infof("[gRPC-Web] GetAvailableModels intercepted: ls=%q", lsURL)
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

	client := &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			// The language server serves HTTPS with a self-signed certificate.
			// Verifying it fails with CERTIFICATE_VERIFY_FAILED, which turned
			// every GetAvailableModels call into "502 Local language server
			// unavailable" and left the IDE dropdown empty ("No Models
			// Available"). InsecureSkipVerify is safe here because the target is
			// restricted to loopback: the request never leaves this machine.
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
	}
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
		customModels := config.GetCustomModels()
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
