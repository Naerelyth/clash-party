package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
)

const (
	protocolVersion = 1
	protocolHeader  = "X-Clash-Party-Helper-Protocol"
	maxJSONBodySize = 16 * 1024
)

type controllerEndpoint struct {
	Type       string `json:"type"`
	SocketPath string `json:"socketPath,omitempty"`
}

type pingResponse struct {
	ProtocolVersion   int      `json:"protocolVersion"`
	HelperVersion     string   `json:"helperVersion"`
	ExecutablePath    string   `json:"executablePath"`
	ExecutableDeleted bool     `json:"executableDeleted"`
	UnitUpToDate      bool     `json:"unitUpToDate"`
	Platform          string   `json:"platform"`
	OwnerUID          uint32   `json:"ownerUid"`
	OwnerGID          uint32   `json:"ownerGid"`
	Capabilities      []string `json:"capabilities"`
}

type sessionInfo struct {
	SessionID  string             `json:"sessionId"`
	CoreName   string             `json:"coreName"`
	PID        int                `json:"pid"`
	StartedAt  string             `json:"startedAt"`
	Controller controllerEndpoint `json:"controller"`
}

type statusResponse struct {
	State   string       `json:"state"`
	Session *sessionInfo `json:"session,omitempty"`
}

type startRequest struct {
	SessionID    string `json:"sessionId"`
	CoreName     string `json:"coreName"`
	WorkDir      string `json:"workDir"`
	SafePath     string `json:"safePath,omitempty"`
	AgeSecretKey string `json:"ageSecretKey,omitempty"`
	ClientPID    int    `json:"clientPid"`
}

type startResponse struct {
	SessionID  string             `json:"sessionId"`
	PID        int                `json:"pid"`
	Controller controllerEndpoint `json:"controller"`
}

type stopRequest struct {
	SessionID string `json:"sessionId"`
	Force     bool   `json:"force,omitempty"`
}

type stopResponse struct {
	SessionID string `json:"sessionId,omitempty"`
	Stopped   bool   `json:"stopped"`
	Reason    string `json:"reason,omitempty"`
}

type detachRequest struct {
	SessionID string `json:"sessionId"`
}

type detachResponse struct {
	SessionID string `json:"sessionId"`
	State     string `json:"state"`
}

type attachRequest struct {
	SessionID string `json:"sessionId"`
	ClientPID int    `json:"clientPid"`
}

type attachResponse struct {
	SessionID  string             `json:"sessionId"`
	PID        int                `json:"pid"`
	Controller controllerEndpoint `json:"controller"`
	State      string             `json:"state"`
	LastSeq    uint64             `json:"lastSeq"`
}

type coreEvent struct {
	Seq    uint64  `json:"seq"`
	TS     int64   `json:"ts"`
	Type   string  `json:"type"`
	Line   string  `json:"line,omitempty"`
	Code   *int    `json:"code,omitempty"`
	Signal *string `json:"signal,omitempty"`
}

type httpError struct {
	Status  int               `json:"-"`
	Code    string            `json:"error"`
	Message string            `json:"message"`
	Details map[string]string `json:"details,omitempty"`
}

func (e *httpError) Error() string {
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

func newHTTPError(status int, code, message string) *httpError {
	return &httpError{Status: status, Code: code, Message: message}
}

func isValidSessionID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func isAllowedHelperCore(name string) bool {
	switch name {
	case "mihomo", "mihomo-alpha", "mihomo-smart", "mihomo-specific":
		return true
	default:
		return false
	}
}

func decodeJSONRequest(w http.ResponseWriter, r *http.Request, dst any) *httpError {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return newHTTPError(http.StatusUnsupportedMediaType, "invalid_content_type", "Content-Type must be application/json")
	}

	reader := http.MaxBytesReader(w, r.Body, maxJSONBodySize)
	defer reader.Close()

	dec := json.NewDecoder(reader)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return newHTTPError(http.StatusRequestEntityTooLarge, "request_too_large", "request body exceeds 16 KiB limit")
		}
		return newHTTPError(http.StatusBadRequest, "invalid_request", err.Error())
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return newHTTPError(http.StatusBadRequest, "invalid_request", "unexpected trailing data after JSON object")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set(protocolHeader, strconv.Itoa(protocolVersion))
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, err *httpError) {
	writeJSON(w, err.Status, err)
}
