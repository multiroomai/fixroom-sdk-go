package fixroom

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// Feedback sends what a user wrote as a ticket in the key's project
// (Tickets Room). What is queued is sent first, so the ticket finds the
// latest logs; the ticket carries the resource (service, release) and the
// user from SetUser, whose email and name Fixroom uses when f leaves them
// out. The project must accept in-app feedback first (Project Settings →
// Tickets Room → In-app feedback), and each key may open 30 tickets an hour.
//
// It never panics and never returns an error value: the result says
// whether Fixroom took it.
func (c *Client) Feedback(ctx context.Context, f Feedback) FeedbackResult {
	if c == nil || !c.enabled {
		return FeedbackResult{Error: "The SDK is disabled."}
	}
	message := strings.TrimSpace(f.Message)
	if message == "" {
		return FeedbackResult{Error: "Feedback needs a message."}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	_ = c.Flush(ctx)
	c.mu.Lock()
	user := c.user
	c.mu.Unlock()
	if user == nil {
		user = map[string]any{}
	}
	body, err := json.Marshal(struct {
		SDK      sdkInfo        `json:"sdk"`
		Message  string         `json:"message"`
		Subject  string         `json:"subject,omitempty"`
		Email    string         `json:"email,omitempty"`
		Name     string         `json:"name,omitempty"`
		Resource map[string]any `json:"resource"`
		User     map[string]any `json:"user"`
	}{sdkInfo{SDKName, Version}, message, f.Subject, f.Email, f.Name, c.resource, user})
	if err != nil {
		return FeedbackResult{Error: "The feedback could not be encoded."}
	}
	reqCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.feedbackURL, bytes.NewReader(body))
	if err != nil {
		return FeedbackResult{Error: "The request could not be built."}
	}
	c.setHeaders(req)
	resp, err := c.httpc.Do(req)
	if err != nil {
		c.debugf("Fixroom is unreachable; the feedback was not sent: %v", err)
		return FeedbackResult{Error: "Fixroom is unreachable."}
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var answer struct {
		ID    string `json:"id"`
		Error string `json:"error"`
	}
	_ = json.Unmarshal(data, &answer)
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && answer.ID != "" {
		return FeedbackResult{OK: true, ID: answer.ID, Status: resp.StatusCode}
	}
	if answer.Error == "" {
		answer.Error = fmt.Sprintf("Fixroom answered %d.", resp.StatusCode)
	}
	return FeedbackResult{Status: resp.StatusCode, Error: answer.Error}
}
