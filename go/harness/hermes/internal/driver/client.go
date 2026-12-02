package driver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"unicode"

	"github.com/kagent-dev/kagent/go/harness/runtime"
	"github.com/kagent-dev/kagent/go/pkg/logging"
)

// SessionKeyHeader names the Hermes conversation for session and memory scoping.
const SessionKeyHeader = "X-Hermes-Session-Key"

// ReasonContentPolicyBlocked is the Hermes failure reason for a turn the
// model provider's safety filter refused. Hermes 0.23.4 starts the turn error
// with it (agent/conversation_loop.py: "content_policy_blocked: <detail>").
const ReasonContentPolicyBlocked = "content_policy_blocked"

// ReasonInsufficientCredits is the failure reason for a turn the provider
// refused for an empty prepaid balance: HTTP 402. Hermes 0.23.4 classifies a
// 402 as billing and fails the turn with its error summary, which starts
// with the status (agent/api_error_summary.py: "HTTP 402: <message>").
const ReasonInsufficientCredits = "insufficient_credits"

// Reasons for other provider and egress statuses. Hermes fails the turn
// with an error summary "HTTP <status>: <message>" after its own retries.
// The homelab egress scanner denies a request with a 503 "request exceeds
// scan work limit" or a 403 "request contains a credential pattern".
const (
	ReasonScanLimit       = "scan_limit"
	ReasonCredentialBlock = "credential_block"
	ReasonRateLimit       = "rate_limit"
	ReasonUpstreamError   = "upstream_error"
)

// publicReasons are the Hermes failure reasons a TurnError may publish. Each
// is a fixed code; the provider text after it is never published.
var publicReasons = []string{ReasonContentPolicyBlocked}

// statusReasons map the HTTP status that starts a Hermes error summary, and
// optional fixed text in the summary, to the reason a TurnError publishes
// for it. The first match wins. The summary text is only matched, never
// published.
var statusReasons = []struct{ prefix, contains, reason string }{
	{"HTTP 402:", "", ReasonInsufficientCredits},
	{"HTTP 503:", "scan work limit", ReasonScanLimit},
	{"HTTP 403:", "credential pattern", ReasonCredentialBlock},
	{"HTTP 429:", "", ReasonRateLimit},
}

// serverStatus is an error summary with a 5xx status.
var serverStatus = regexp.MustCompile(`^HTTP 5[0-9][0-9]:`)

// TurnError is a Hermes turn that ended without a usable answer. Its status
// and an allowlisted reason code are safe to publish; Detail comes from
// Hermes and is only logged.
type TurnError struct {
	Status string
	Detail string
}

// Reason returns the allowlisted failure reason that starts Detail, or "".
func (e *TurnError) Reason() string {
	for _, reason := range publicReasons {
		if rest, ok := strings.CutPrefix(e.Detail, reason); ok && (rest == "" || rest[0] == ':') {
			return reason
		}
	}
	for _, m := range statusReasons {
		if strings.HasPrefix(e.Detail, m.prefix) && strings.Contains(e.Detail, m.contains) {
			return m.reason
		}
	}
	if serverStatus.MatchString(e.Detail) {
		return ReasonUpstreamError
	}
	return ""
}

func (e *TurnError) Error() string {
	if e.Detail != "" {
		return fmt.Sprintf("Hermes turn %s: %.300s", e.Status, e.Detail)
	}
	return "Hermes turn " + e.Status
}

// Public is the failure message the A2A task carries.
func (e *TurnError) Public() string {
	switch e.Status {
	case "failed":
		if reason := e.Reason(); reason != "" {
			return "Hermes turn failed: " + reason
		}
		return "Hermes turn failed"
	case "cancelled":
		return "Hermes turn was cancelled"
	case "completed", "incomplete":
		return "Hermes turn finished without an answer"
	default:
		// A non-terminal status, such as a turn waiting on an approval. The
		// adapter never polls, so a turn never waits on a person.
		return "Hermes turn did not settle"
	}
}

// client calls the Hermes API server on loopback.
type client struct {
	baseURL  string
	key      string
	http     *http.Client
	maxBytes int
}

type request struct {
	SessionKey     string
	IdempotencyKey string
	Instructions   string
	Input          string
	Images         []runtime.Image
	// PreviousResponseID chains the turn to that stored response. Empty
	// chains it to the latest response of the session key's conversation.
	PreviousResponseID string
}

type usage struct {
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
}

type reply struct {
	ID     string
	Model  string
	Status string
	Text   string
	Usage  *usage
}

type responsesRequest struct {
	// Input is the prompt text, or one user message item when the turn
	// carries images.
	Input        any    `json:"input"`
	Instructions string `json:"instructions,omitempty"`
	Store        bool   `json:"store"`
	// Stream asks for Server-Sent Events: text deltas as the model writes
	// them, then the settled response.
	Stream bool `json:"stream"`
	// Hermes refuses a request with both fields.
	Conversation       string `json:"conversation,omitempty"`
	PreviousResponseID string `json:"previous_response_id,omitempty"`
}

type inputItem struct {
	Role    string         `json:"role"`
	Content []inputContent `json:"content"`
}

type inputContent struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	ImageURL string `json:"image_url,omitempty"`
}

// responsesInput is r's Responses input: the plain text, or a user message
// with the text and each image as a data URL, which Hermes passes to the
// model as image_url parts.
func responsesInput(r request) any {
	if len(r.Images) == 0 {
		return r.Input
	}
	content := []inputContent{{Type: "input_text", Text: r.Input}}
	for _, image := range r.Images {
		content = append(content, inputContent{Type: "input_image", ImageURL: "data:" + image.MediaType + ";base64," + base64.StdEncoding.EncodeToString(image.Data)})
	}
	return []inputItem{{Role: "user", Content: content}}
}

// errPreviousNotFound is a Hermes 404 for a request that named a previous
// response: the response store no longer holds it.
var errPreviousNotFound = errors.New("Hermes has no stored previous response")

type responsesBody struct {
	ID     string `json:"id"`
	Model  string `json:"model"`
	Status string `json:"status"`
	Output []struct {
		Type    string `json:"type"`
		Role    string `json:"role"`
		Phase   string `json:"phase"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"output"`
	Usage *usage `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// validSessionKey reports whether Hermes accepts key in SessionKeyHeader:
// at most 256 characters and no control characters.
func validSessionKey(key string) bool {
	if key == "" || len(key) > 256 {
		return false
	}
	for _, r := range key {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

// Text is one fragment of the answer as the model writes it. Break is true
// on the first fragment after a tool call: the text before the call was a
// progress note, not the answer.
type Text struct {
	Delta string
	Break bool
}

// respond runs one turn with one streamed /v1/responses call. It calls
// onText with each text fragment as Hermes streams it, and returns when the
// turn settles. The answer is the settled response's, never the fragments':
// they also hold the progress notes the answer leaves out. onText may be nil.
//
// The session key goes in SessionKeyHeader. The turn chains to
// r.PreviousResponseID, or else the session key names the `conversation`:
// at v0.23.4 the header alone scopes the session but does not replay its
// transcript. The idempotency key makes a retry of the same task return the
// first result; Hermes keeps one record for a streamed and a plain call. A
// TurnError returns with the usage Hermes reported.
func (c *client) respond(ctx context.Context, r request, onText func(Text)) (reply, error) {
	if !validSessionKey(r.SessionKey) {
		return reply{}, fmt.Errorf("invalid Hermes session key")
	}
	payload := responsesRequest{Input: responsesInput(r), Instructions: r.Instructions, Store: true, Stream: true, PreviousResponseID: r.PreviousResponseID}
	if r.PreviousResponseID == "" {
		payload.Conversation = r.SessionKey
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return reply{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(c.baseURL, "/")+"/v1/responses", bytes.NewReader(body))
	if err != nil {
		return reply{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set(SessionKeyHeader, r.SessionKey)
	if r.IdempotencyKey != "" {
		req.Header.Set("Idempotency-Key", r.IdempotencyKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return reply{}, fmt.Errorf("call Hermes: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK && isEventStream(resp.Header.Get("Content-Type")) {
		out, err := c.readStream(resp.Body, onText)
		if err != nil {
			return reply{}, err
		}
		return settle(out)
	}
	// Hermes answers a refused request, before any turn starts, with one
	// JSON body.
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(c.maxBytes)+1))
	if err != nil {
		return reply{}, fmt.Errorf("read Hermes response: %w", err)
	}
	if len(data) > c.maxBytes {
		return reply{}, fmt.Errorf("Hermes response larger than %d bytes", c.maxBytes)
	}
	var out responsesBody
	decodeErr := json.Unmarshal(data, &out)
	if resp.StatusCode != http.StatusOK {
		// Hermes' message can carry provider text, so only the log has it.
		if decodeErr == nil && out.Error != nil && out.Error.Message != "" {
			logging.FromContext(ctx).WarnContext(ctx, "Hermes API server refused the turn", "status", resp.StatusCode, "error", fmt.Sprintf("%.300s", out.Error.Message))
		}
		if resp.StatusCode == http.StatusNotFound && r.PreviousResponseID != "" {
			return reply{}, fmt.Errorf("Hermes HTTP %d: %w", resp.StatusCode, errPreviousNotFound)
		}
		return reply{}, fmt.Errorf("Hermes HTTP %d", resp.StatusCode)
	}
	if decodeErr != nil {
		return reply{}, fmt.Errorf("decode Hermes response: %w", decodeErr)
	}
	return settle(out)
}

func isEventStream(contentType string) bool {
	media, _, _ := strings.Cut(contentType, ";")
	return strings.EqualFold(strings.TrimSpace(media), "text/event-stream")
}

// streamEvent is the part of a Responses stream event the client reads.
type streamEvent struct {
	Type  string `json:"type"`
	Delta string `json:"delta"`
	Item  struct {
		Type string `json:"type"`
	} `json:"item"`
	Response *responsesBody `json:"response"`
}

// readStream reads Hermes' Responses events until the turn settles and
// returns the settled response: the body of the response.completed,
// response.incomplete, response.failed or response.cancelled event, which
// is the same as a plain call's. One event is at most maxBytes; the stream
// has no total bound, as it holds each tool result more than once.
func (c *client) readStream(body io.Reader, onText func(Text)) (responsesBody, error) {
	reader := bufio.NewReader(body)
	var data bytes.Buffer
	pendingBreak := false
	for {
		line, err := readLine(reader, c.maxBytes)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return responsesBody{}, fmt.Errorf("Hermes stream ended before the turn settled")
			}
			return responsesBody{}, fmt.Errorf("read Hermes stream: %w", err)
		}
		if line != "" {
			// Comments (": keepalive"), event names and ids carry nothing
			// the event's own type does not.
			if value, ok := strings.CutPrefix(line, "data:"); ok {
				if data.Len()+len(value) > c.maxBytes {
					return responsesBody{}, fmt.Errorf("Hermes stream event larger than %d bytes", c.maxBytes)
				}
				if data.Len() > 0 {
					data.WriteByte('\n')
				}
				data.WriteString(strings.TrimPrefix(value, " "))
			}
			continue
		}
		if data.Len() == 0 {
			continue
		}
		var event streamEvent
		err = json.Unmarshal(data.Bytes(), &event)
		data.Reset()
		if err != nil {
			return responsesBody{}, fmt.Errorf("decode Hermes stream event: %w", err)
		}
		switch event.Type {
		case "response.output_text.delta":
			if event.Delta != "" && onText != nil {
				onText(Text{Delta: event.Delta, Break: pendingBreak})
			}
			if event.Delta != "" {
				pendingBreak = false
			}
		case "response.output_item.added":
			if event.Item.Type == "function_call" {
				pendingBreak = true
			}
		case "response.completed", "response.incomplete", "response.failed", "response.cancelled":
			if event.Response == nil {
				return responsesBody{}, fmt.Errorf("Hermes %s event has no response", event.Type)
			}
			return *event.Response, nil
		}
	}
}

// readLine reads one line without its line ending, refusing a line longer
// than limit.
func readLine(r *bufio.Reader, limit int) (string, error) {
	var line []byte
	for {
		chunk, isPrefix, err := r.ReadLine()
		if err != nil {
			return "", err
		}
		if len(line)+len(chunk) > limit {
			return "", fmt.Errorf("Hermes stream line larger than %d bytes", limit)
		}
		line = append(line, chunk...)
		if !isPrefix {
			return string(line), nil
		}
	}
}

// settle maps a settled Responses body to the turn's answer or TurnError.
func settle(out responsesBody) (reply, error) {
	result := reply{ID: out.ID, Model: out.Model, Status: out.Status, Usage: out.Usage}
	switch out.Status {
	case "completed", "incomplete":
		// An incomplete turn ran out of its iteration budget and still holds
		// the agent's wrap-up, which is a usable answer.
	case "failed", "cancelled":
		turnErr := &TurnError{Status: out.Status}
		if out.Error != nil {
			turnErr.Detail = out.Error.Message
		}
		return result, turnErr
	default:
		return result, &TurnError{Status: out.Status}
	}
	var text strings.Builder
	for _, item := range out.Output {
		// Commentary items are progress notes, never the answer.
		if item.Type != "message" || item.Role != "assistant" || item.Phase == "commentary" {
			continue
		}
		for _, part := range item.Content {
			if part.Type == "output_text" {
				text.WriteString(part.Text)
			}
		}
	}
	if text.Len() == 0 {
		return result, &TurnError{Status: out.Status, Detail: "no answer"}
	}
	result.Text = text.String()
	return result, nil
}

// forget deletes a stored response. Hermes also drops a conversation name
// that points at it, and the response's idempotency record.
func (c *client) forget(ctx context.Context, responseID string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, strings.TrimSuffix(c.baseURL, "/")+"/v1/responses/"+url.PathEscape(responseID), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("call Hermes: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, int64(c.maxBytes)))
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("Hermes HTTP %d", resp.StatusCode)
	}
	return nil
}
