package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"

	"github.com/WadeCappa/notes/internal/auth"
	"github.com/WadeCappa/notes/internal/httpx"
)

const (
	maxBodyBytes = 4 << 20 // 4MiB; matches internal/httpx
	maxBatchSize = 100
)

type server struct {
	backend Backend
}

// Routes registers the stateless Streamable HTTP MCP endpoints on mux. It
// expects to be mounted behind httpx.RequireUser so every POST /mcp request
// carries an authenticated tenant ID.
func Routes(mux *http.ServeMux, backend Backend) {
	s := &server{backend: backend}
	mux.HandleFunc("POST /mcp", s.handlePost)
	mux.HandleFunc("GET /mcp", s.handleMethodNotAllowed)
	mux.HandleFunc("DELETE /mcp", s.handleDelete)
}

func (s *server) handleMethodNotAllowed(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Allow", "POST, DELETE")
	httpx.WriteJSON(w, http.StatusMethodNotAllowed, map[string]string{
		"error": "GET /mcp is not supported; this server does not open standalone SSE streams",
		"hint":  "send JSON-RPC 2.0 requests to POST /mcp",
	})
}

func (s *server) handleDelete(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) handlePost(w http.ResponseWriter, r *http.Request) {
	userId, err := httpx.UserId(r)
	if err != nil {
		httpx.Fail(w, r, err)
		return
	}

	if r.Body == nil {
		writeRPC(w, http.StatusOK, errorResponse(nullID, errCodeParse, "parse error: empty request body"))
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeRPC(w, http.StatusRequestEntityTooLarge, errorResponse(nullID, errCodeInvalidRequest, "request body exceeds 4MiB limit"))
			return
		}
		writeRPC(w, http.StatusBadRequest, errorResponse(nullID, errCodeParse, "parse error: reading request body"))
		return
	}

	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		writeRPC(w, http.StatusOK, errorResponse(nullID, errCodeParse, "parse error: empty request body"))
		return
	}

	var top json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if err := dec.Decode(&top); err != nil {
		writeRPC(w, http.StatusOK, errorResponse(nullID, errCodeParse, fmt.Sprintf("parse error: %v", err)))
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeRPC(w, http.StatusOK, errorResponse(nullID, errCodeParse, "parse error: unexpected trailing data"))
		return
	}

	top = bytes.TrimSpace(top)
	if len(top) > 0 && top[0] == '[' {
		var batch []json.RawMessage
		if err := json.Unmarshal(top, &batch); err != nil {
			writeRPC(w, http.StatusOK, errorResponse(nullID, errCodeParse, fmt.Sprintf("parse error: %v", err)))
			return
		}
		if len(batch) == 0 {
			writeRPC(w, http.StatusOK, errorResponse(nullID, errCodeInvalidRequest, "invalid request: empty batch"))
			return
		}
		if len(batch) > maxBatchSize {
			writeRPC(w, http.StatusOK, errorResponse(nullID, errCodeInvalidRequest, fmt.Sprintf("invalid request: batch exceeds maximum size of %d", maxBatchSize)))
			return
		}
		responses := make([]*rpcResponse, 0, len(batch))
		for _, item := range batch {
			if resp := s.handleMessage(r.Context(), userId, item); resp != nil {
				responses = append(responses, resp)
			}
		}
		if len(responses) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		writeRPC(w, http.StatusOK, responses)
		return
	}

	resp := s.handleMessage(r.Context(), userId, top)
	if resp == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	writeRPC(w, http.StatusOK, resp)
}

func (s *server) handleMessage(ctx context.Context, userId auth.UserId, raw json.RawMessage) *rpcResponse {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errorResponse(nullID, errCodeInvalidRequest, "invalid request: expected JSON object")
	}

	var req rpcRequest
	if err := json.Unmarshal(trimmed, &req); err != nil {
		return errorResponse(nullID, errCodeInvalidRequest, fmt.Sprintf("invalid request: %v", err))
	}

	isNotification := len(req.ID) == 0
	errID := nullID
	if !isNotification {
		if !isValidRequestID(req.ID) {
			return errorResponse(nullID, errCodeInvalidRequest, "invalid request: id must be a string or number")
		}
		errID = bytes.TrimSpace(req.ID)
	}

	if req.JSONRPC != jsonRPCVersion {
		return errorResponse(errID, errCodeInvalidRequest, `invalid request: jsonrpc must be "2.0"`)
	}
	if req.Method == "" {
		return errorResponse(errID, errCodeInvalidRequest, "invalid request: method is required")
	}
	if isNotification {
		return nil
	}

	switch req.Method {
	case "initialize":
		return s.handleInitialize(errID, req.Params)
	case "ping":
		var params struct{}
		if err := decodeObjectParams(req.Params, &params); err != nil {
			return errorResponse(errID, errCodeInvalidParams, err.Error())
		}
		return resultResponse(errID, struct{}{})
	case "tools/list":
		var params struct{}
		if err := decodeObjectParams(req.Params, &params); err != nil {
			return errorResponse(errID, errCodeInvalidParams, err.Error())
		}
		return resultResponse(errID, toolsListResult{Tools: toolDefinitions()})
	case "tools/call":
		return s.handleToolsCall(ctx, userId, errID, req.Params)
	default:
		return errorResponse(errID, errCodeMethodNotFound, fmt.Sprintf("method not found: %q", req.Method))
	}
}

func (s *server) handleInitialize(id json.RawMessage, rawParams json.RawMessage) *rpcResponse {
	var params initializeParams
	if err := decodeObjectParams(rawParams, &params); err != nil {
		return errorResponse(id, errCodeInvalidParams, err.Error())
	}
	return resultResponse(id, initializeResult{
		ProtocolVersion: negotiateProtocolVersion(params.ProtocolVersion),
		Capabilities: serverCapabilities{
			Tools: &toolsCapability{ListChanged: false},
		},
		ServerInfo: serverInfo{
			Name:    serverName,
			Version: serverVersion,
		},
		Instructions: serverInstructions,
	})
}

func (s *server) handleToolsCall(ctx context.Context, userId auth.UserId, id json.RawMessage, rawParams json.RawMessage) *rpcResponse {
	if len(bytes.TrimSpace(rawParams)) == 0 {
		return errorResponse(id, errCodeInvalidParams, "invalid params: tool call params are required")
	}
	var params toolCallParams
	if err := decodeObjectParams(rawParams, &params); err != nil {
		return errorResponse(id, errCodeInvalidParams, err.Error())
	}
	if params.Name == "" {
		return errorResponse(id, errCodeInvalidParams, "invalid params: tool name is required")
	}
	if trimmedArgs := bytes.TrimSpace(params.Arguments); len(trimmedArgs) > 0 && !bytes.Equal(trimmedArgs, []byte("null")) && trimmedArgs[0] != '{' {
		return errorResponse(id, errCodeInvalidParams, "invalid params: arguments must be a JSON object")
	}

	rawResult, found, err := s.dispatchTool(ctx, userId, params.Name, params.Arguments)
	if !found {
		return errorResponse(id, errCodeInvalidParams, fmt.Sprintf("unknown tool: %q", params.Name))
	}
	result, rpcErr := s.toolResponse(params.Name, rawResult, err)
	if rpcErr != nil {
		return &rpcResponse{
			JSONRPC: jsonRPCVersion,
			ID:      id,
			Error:   rpcErr,
		}
	}
	return resultResponse(id, result)
}

func writeRPC(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		log.Printf("encoding mcp response body: %v", err)
	}
}
