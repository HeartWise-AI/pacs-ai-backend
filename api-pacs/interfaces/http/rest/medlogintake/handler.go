// Package medlogintake is the internal endpoint through which other PACS-AI
// services (cardio-agent chat, study-service) send AI usage events to the
// central log: POST /api/v1/internal/medlog/events.
package medlogintake

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"strings"

	"api-pacs/internal/medlog"
)

// TokensEnv lists producer:token pairs, comma-separated
// (cardio-agent:<token>,study-service:<token>).
const TokensEnv = "MEDLOG_SERVICE_TOKENS"

// MaxBodyBytes bounds one request.
const MaxBodyBytes = 512 * 1024

// Handler serves the intake.
type Handler struct {
	Intake *medlog.Intake
	// Tokens maps a token to its producer.
	Tokens map[string]string
}

// ParseTokens reads producer:token pairs.
func ParseTokens(value string) map[string]string {
	tokens := map[string]string{}
	for _, pair := range strings.Split(value, ",") {
		producer, token, ok := strings.Cut(strings.TrimSpace(pair), ":")
		producer, token = strings.TrimSpace(producer), strings.TrimSpace(token)
		if ok && producer != "" && len(token) >= 24 {
			tokens[token] = producer
		}
	}
	return tokens
}

// FromEnv builds the tokens from MEDLOG_SERVICE_TOKENS.
func FromEnv() map[string]string { return ParseTokens(os.Getenv(TokensEnv)) }

func (h *Handler) producer(r *http.Request) (string, bool) {
	authorization := r.Header.Get("Authorization")
	if !strings.HasPrefix(authorization, "Bearer ") {
		return "", false
	}
	presented := strings.TrimSpace(strings.TrimPrefix(authorization, "Bearer "))
	for token, producer := range h.Tokens {
		if subtle.ConstantTimeCompare([]byte(presented), []byte(token)) == 1 {
			return producer, true
		}
	}
	return "", false
}

type response struct {
	Success bool                  `json:"success"`
	Error   string                `json:"error,omitempty"`
	Index   *int                  `json:"index,omitempty"`
	Detail  string                `json:"detail,omitempty"`
	Results []medlog.IntakeResult `json:"results,omitempty"`
}

func write(w http.ResponseWriter, status int, body response) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// ServeHTTP accepts {"events": [...]}.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h == nil || h.Intake == nil || len(h.Tokens) == 0 {
		write(w, http.StatusServiceUnavailable, response{Error: "not_configured"})
		return
	}
	producer, ok := h.producer(r)
	if !ok {
		write(w, http.StatusUnauthorized, response{Error: "unauthorized"})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxBodyBytes+1))
	if err != nil {
		write(w, http.StatusBadRequest, response{Error: "invalid"})
		return
	}
	if len(body) > MaxBodyBytes {
		write(w, http.StatusRequestEntityTooLarge, response{Error: "too_large"})
		return
	}
	events, err := medlog.DecodeIntake(body)
	if err == nil {
		var results []medlog.IntakeResult
		results, err = h.Intake.Accept(r.Context(), producer, events)
		if err == nil {
			status := http.StatusOK
			for _, result := range results {
				if result.Outcome == "created" {
					status = http.StatusCreated
				}
			}
			write(w, status, response{Success: true, Results: results})
			return
		}
	}
	var intakeErr *medlog.IntakeError
	if !errors.As(err, &intakeErr) {
		log.Printf("[medlog] intake from %s failed: %v", producer, err)
		write(w, http.StatusInternalServerError, response{Error: "server_error"})
		return
	}
	index := intakeErr.Index
	body2 := response{Error: intakeErr.Kind.Error(), Index: &index, Detail: intakeErr.Detail}
	switch {
	case errors.Is(err, medlog.ErrIntakeForbidden):
		write(w, http.StatusForbidden, body2)
	case errors.Is(err, medlog.ErrIntakeConflict), errors.Is(err, medlog.ErrParentPending):
		write(w, http.StatusConflict, body2)
	default:
		write(w, http.StatusBadRequest, body2)
	}
}
