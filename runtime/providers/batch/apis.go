package batch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
)

// claude is Claude's Message Batches API.
type claude struct{}

const (
	claudeMessages = "/v1/messages"
	claudeBatches  = "/v1/messages/batches"
)

func (claude) takes(path string) bool { return path == claudeMessages }

func (claude) prepare(_ context.Context, _ *caller, lines []line) (prepared, error) {
	type request struct {
		CustomID string          `json:"custom_id"`
		Params   json.RawMessage `json:"params"`
	}
	in := struct {
		Requests []request `json:"requests"`
	}{Requests: make([]request, len(lines))}
	for i, l := range lines {
		in.Requests[i] = request{CustomID: l.id, Params: l.body}
	}
	return json.Marshal(in)
}

func (claude) submit(ctx context.Context, c *caller, ready prepared) (string, error) {
	var out struct {
		ID string `json:"id"`
	}
	err := c.send(ctx, &request{
		method: http.MethodPost, path: claudeBatches, contentType: contentJSON, body: ready, timeout: transferTimeout,
		finish: true,
	}, &out)
	var status *statusError
	if errors.As(err, &status) && status.status == http.StatusTooManyRequests { // and it lasts
		err = fmt.Errorf("%w: %w", errQueueFull, err)
	}
	return out.ID, err
}

// claudeErrors is the status the Messages API gives each type of error.
var claudeErrors = map[string]int{
	"invalid_request_error": http.StatusBadRequest,
	"authentication_error":  http.StatusUnauthorized,
	"permission_error":      http.StatusForbidden,
	"not_found_error":       http.StatusNotFound,
	"request_too_large":     http.StatusRequestEntityTooLarge,
	"rate_limit_error":      http.StatusTooManyRequests,
	"overloaded_error":      statusOverloaded,
}

func (claude) results(ctx context.Context, c *caller, id string) (map[string]answer, state, error) {
	var batch struct {
		Status string `json:"processing_status"`
	}
	if err := c.get(ctx, claudeBatches+"/"+id, &batch); err != nil || batch.Status != "ended" {
		return nil, processing, err
	}
	answers := map[string]answer{}
	err := c.eachLine(ctx, claudeBatches+"/"+id+"/results", func(dec *json.Decoder) error {
		var l struct {
			CustomID string `json:"custom_id"`
			Result   struct {
				Type    string          `json:"type"`
				Message json.RawMessage `json:"message"`
				Error   json.RawMessage `json:"error"`
			} `json:"result"`
		}
		if err := dec.Decode(&l); err != nil {
			return err
		}
		switch l.Result.Type {
		case "succeeded":
			answers[l.CustomID] = answer{status: http.StatusOK, body: l.Result.Message}
		case "errored":
			var e struct {
				Error struct {
					Type string `json:"type"`
				} `json:"error"`
			}
			_ = json.Unmarshal(l.Result.Error, &e)
			status, ok := claudeErrors[e.Error.Type]
			if !ok {
				status = http.StatusInternalServerError
			}
			answers[l.CustomID] = answer{status: status, body: l.Result.Error}
		default: // expired or canceled
			answers[l.CustomID] = notRun(l.Result.Type)
		}
		return nil
	})
	return answers, done, err
}

func (claude) cancel(ctx context.Context, c *caller, id string) error {
	var out struct{}
	return c.sendJSON(ctx, claudeBatches+"/"+id+"/cancel", requestTimeout, struct{}{}, &out)
}

func (claude) discard(ctx context.Context, c *caller, id string, _ prepared) error {
	if id == "" {
		return nil
	}
	_, err := c.do(ctx, &request{method: http.MethodDelete, path: claudeBatches + "/" + id, timeout: requestTimeout})
	return err
}

// notRun answers a call that the batch ended without running. It is no error that a retry
// would help with: that would wait for another batch.
func notRun(why string) answer {
	body, _ := json.Marshal(map[string]any{"error": map[string]string{
		"type": "batch_" + why, "message": "the batch ended before this call was run: " + why}})
	return answer{status: http.StatusConflict, body: body}
}

// openAI is OpenAI's Batch API.
type openAI struct{}

const (
	openAIFiles     = "/v1/files"
	openAIBatches   = "/v1/batches"
	openAIResponses = "/v1/responses"

	// keepSeconds is how long OpenAI keeps the files of a batch that were not deleted.
	keepSeconds = 7 * 24 * 60 * 60
	keepFrom    = "created_at"
)

func (openAI) takes(path string) bool {
	return path == openAIResponses || path == "/v1/chat/completions"
}

// prepare uploads the calls: what is ready is the id of the file.
func (openAI) prepare(ctx context.Context, c *caller, lines []line) (prepared, error) {
	form, contentType, err := openAIForm(c.path, lines)
	if err != nil {
		return nil, err
	}
	var uploaded struct {
		ID string `json:"id"`
	}
	err = c.send(ctx, &request{
		method: http.MethodPost, path: openAIFiles, contentType: contentType, body: form, timeout: transferTimeout,
	}, &uploaded)
	return prepared(uploaded.ID), err
}

func (openAI) submit(ctx context.Context, c *caller, ready prepared) (string, error) {
	var batch struct {
		ID string `json:"id"`
	}
	err := c.sendJSON(ctx, openAIBatches, requestTimeout, map[string]any{
		"input_file_id": string(ready), "endpoint": c.path, "completion_window": "24h",
		"output_expires_after": map[string]any{"anchor": keepFrom, "seconds": keepSeconds},
	}, &batch)
	return batch.ID, err
}

// openAIForm is the form that uploads lines, calls to path, as a batch's file.
func openAIForm(path string, lines []line) (form []byte, contentType string, err error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for _, field := range [][2]string{
		{"purpose", "batch"}, {"expires_after[anchor]", keepFrom}, {"expires_after[seconds]", strconv.Itoa(keepSeconds)},
	} {
		if fieldErr := w.WriteField(field[0], field[1]); fieldErr != nil {
			return nil, "", fieldErr
		}
	}
	file, err := w.CreateFormFile("file", "batch.jsonl")
	if err != nil {
		return nil, "", err
	}
	enc := json.NewEncoder(file)
	for _, l := range lines {
		if path == openAIResponses {
			l.body = unstored(l.body)
		}
		entry := map[string]any{"custom_id": l.id, "method": http.MethodPost, "url": path, "body": l.body}
		if encErr := enc.Encode(entry); encErr != nil {
			return nil, "", encErr
		}
	}
	err = w.Close()
	return buf.Bytes(), w.FormDataContentType(), err
}

// unstored tells the Responses API not to keep the call and its answer, which it otherwise
// does by itself for 30 days, unless the call says what it wants.
func unstored(body json.RawMessage) json.RawMessage {
	var call map[string]json.RawMessage
	if json.Unmarshal(body, &call) != nil || call["store"] != nil {
		return body
	}
	call["store"] = json.RawMessage("false")
	out, err := json.Marshal(call)
	if err != nil {
		return body
	}
	return out
}

// openAIBatch is a batch as OpenAI reports it.
type openAIBatch struct {
	Status     string `json:"status"`
	OutputFile string `json:"output_file_id"`
	ErrorFile  string `json:"error_file_id"`
	Errors     struct {
		Data []struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"data"`
	} `json:"errors"`
}

func (openAI) results(ctx context.Context, c *caller, id string) (map[string]answer, state, error) {
	var batch openAIBatch
	if err := c.get(ctx, openAIBatches+"/"+id, &batch); err != nil {
		return nil, processing, err
	}
	switch batch.Status {
	case "completed", "expired", "cancelled": //nolint:misspell // the API's
	case "failed":
		reasons := make([]string, len(batch.Errors.Data))
		for i, e := range batch.Errors.Data {
			if e.Code == "token_limit_exceeded" {
				return nil, processing, fmt.Errorf("%w: %s", errQueueFull, e.Message)
			}
			reasons[i] = e.Message
		}
		return nil, processing, &failedBatch{reason: strings.Join(reasons, "; ")}
	case "validating":
		return nil, checking, nil
	default:
		return nil, processing, nil
	}
	answers := map[string]answer{}
	for _, file := range []string{batch.OutputFile, batch.ErrorFile} {
		if file == "" {
			continue
		}
		if err := c.eachLine(ctx, openAIFiles+"/"+file+"/content", func(dec *json.Decoder) error {
			return openAILine(dec, answers)
		}); err != nil {
			return nil, processing, err
		}
	}
	return answers, done, nil
}

func (openAI) discard(ctx context.Context, c *caller, id string, ready prepared) error {
	var batch openAIBatch
	var errs []error
	if id != "" {
		errs = append(errs, c.get(ctx, openAIBatches+"/"+id, &batch))
	}
	for _, file := range []string{string(ready), batch.OutputFile, batch.ErrorFile} {
		if file != "" {
			_, err := c.do(ctx, &request{method: http.MethodDelete, path: openAIFiles + "/" + file, timeout: requestTimeout})
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func openAILine(dec *json.Decoder, answers map[string]answer) error {
	var l struct {
		CustomID string `json:"custom_id"`
		Response *struct {
			Status int             `json:"status_code"`
			Body   json.RawMessage `json:"body"`
		} `json:"response"`
		Error *struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := dec.Decode(&l); err != nil {
		return err
	}
	switch {
	case l.Response != nil:
		answers[l.CustomID] = answer{status: l.Response.Status, body: l.Response.Body}
	case l.Error != nil:
		answers[l.CustomID] = notRun(strings.TrimPrefix(l.Error.Code, "batch_"))
	}
	return nil
}

func (openAI) cancel(ctx context.Context, c *caller, id string) error {
	var out struct{}
	return c.sendJSON(ctx, openAIBatches+"/"+id+"/cancel", requestTimeout, struct{}{}, &out)
}
