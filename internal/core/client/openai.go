package client

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/openai/openai-go"
	"github.com/openai/openai-go/option"
	"github.com/pragmaticcs/cawder/internal/core/common"
)

type SamplingParams struct {
	Temperature       *float64
	TopP              *float64
	TopK              *int
	MinP              *float64
	RepetitionPenalty *float64
	PresencePenalty   *float64
	FrequencyPenalty  *float64
	Extra             map[string]any
}

type OpenAIClient struct {
	api openai.Client
}

type OpenAIResponse struct {
	Content openai.ChatCompletionChunk
	Usage   *openai.CompletionUsage
	Error   error
}

func NewOpenAIClient(baseUrl string, apiKey string) *OpenAIClient {
	httpClient := &http.Client{
		Transport: &sseFilterTransport{
			base: http.DefaultTransport,
		},
	}

	api := openai.NewClient(
		option.WithBaseURL(baseUrl),
		option.WithAPIKey(apiKey),
		option.WithHTTPClient(httpClient),
	)
	return &OpenAIClient{
		api: api,
	}
}

func (c *OpenAIClient) Invoke(
	ctx context.Context,
	modelName string,
	messages []openai.ChatCompletionMessageParamUnion,
	tools []openai.ChatCompletionToolParam,
	sampling SamplingParams,
) <-chan OpenAIResponse {
	params := openai.ChatCompletionNewParams{
		Model:    modelName,
		Messages: messages,
		StreamOptions: openai.ChatCompletionStreamOptionsParam{
			IncludeUsage: openai.Bool(true),
		},
	}

	if len(tools) > 0 {
		params.Tools = tools
	}

	if sampling.Temperature != nil {
		params.Temperature = openai.Float(*sampling.Temperature)
	}
	if sampling.TopP != nil {
		params.TopP = openai.Float(*sampling.TopP)
	}
	if sampling.PresencePenalty != nil {
		params.PresencePenalty = openai.Float(*sampling.PresencePenalty)
	}
	if sampling.FrequencyPenalty != nil {
		params.FrequencyPenalty = openai.Float(*sampling.FrequencyPenalty)
	}

	var opts []option.RequestOption
	if sampling.TopK != nil {
		opts = append(opts, option.WithJSONSet("top_k", *sampling.TopK))
	}
	if sampling.MinP != nil {
		opts = append(opts, option.WithJSONSet("min_p", *sampling.MinP))
	}
	if sampling.RepetitionPenalty != nil {
		opts = append(opts,
			option.WithJSONSet("repeat_penalty", *sampling.RepetitionPenalty),
			option.WithJSONSet("repetition_penalty", *sampling.RepetitionPenalty),
		)
	}
	for k, v := range sampling.Extra {
		opts = append(opts, option.WithJSONSet(k, v))
	}

	stream := c.api.Chat.Completions.NewStreaming(ctx, params, opts...)

	out := make(chan OpenAIResponse)
	go func() {
		defer close(out)
		defer func() { _ = stream.Close() }()

		for stream.Next() {
			chunk := stream.Current()
			var usage *openai.CompletionUsage
			if chunk.Usage.TotalTokens > 0 || chunk.Usage.PromptTokens > 0 {
				usage = &chunk.Usage
			}
			if !common.TrySend(ctx, out, OpenAIResponse{
				Content: chunk,
				Usage:   usage,
			}) {
				return
			}
		}
		if err := stream.Err(); err != nil {
			common.TrySend(ctx, out, OpenAIResponse{
				Error: fmt.Errorf("openai stream decode error: %w", err),
			})
		}
	}()
	return out
}

type sseFilterTransport struct {
	base http.RoundTripper
}

func (t *sseFilterTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}

	resp, err := base.RoundTrip(req)
	if err != nil {
		return nil, err
	}

	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(contentType, "text/event-stream") {
		resp.Body = newSSEFilterReader(resp.Body)
	}
	return resp, nil
}

type sseFilterReader struct {
	pipeR     *io.PipeReader
	rc        io.ReadCloser
	closeOnce sync.Once
	closeErr  error
}

func (r *sseFilterReader) Read(p []byte) (int, error) {
	return r.pipeR.Read(p)
}

func (r *sseFilterReader) closeBody() error {
	r.closeOnce.Do(func() {
		r.closeErr = r.rc.Close()
	})
	return r.closeErr
}

func (r *sseFilterReader) Close() error {
	_ = r.pipeR.Close()
	return r.closeBody()
}

func newSSEFilterReader(rc io.ReadCloser) io.ReadCloser {
	pr, pw := io.Pipe()
	reader := &sseFilterReader{
		pipeR: pr,
		rc:    rc,
	}

	go func() {
		defer func() { _ = reader.closeBody() }()

		r := bufio.NewReaderSize(rc, 32*1024)
		var eventBuffer bytes.Buffer
		hasData := false

		for {
			line, err := r.ReadBytes('\n')
			if len(line) > 0 {
				trimmed := bytes.TrimRight(line, "\r\n")
				switch {
				case len(trimmed) > 0 && trimmed[0] == ':':
					// SSE comment (e.g. keep-alive ping) - drop it
				case len(bytes.TrimSpace(trimmed)) == 0:
					if hasData {
						eventBuffer.WriteByte('\n')
						if _, wErr := pw.Write(eventBuffer.Bytes()); wErr != nil {
							_ = pw.CloseWithError(wErr)
							return
						}
					}
					eventBuffer.Reset()
					hasData = false
				case bytes.HasPrefix(trimmed, []byte("data:")):
					if len(bytes.TrimSpace(trimmed[5:])) > 0 {
						hasData = true
						eventBuffer.Write(trimmed)
						eventBuffer.WriteByte('\n')
					}
				default:
					eventBuffer.Write(trimmed)
					eventBuffer.WriteByte('\n')
				}
			}

			if err != nil {
				if err != io.EOF {
					_ = pw.CloseWithError(err)
				} else {
					if hasData && eventBuffer.Len() > 0 {
						eventBuffer.WriteByte('\n')
						_, _ = pw.Write(eventBuffer.Bytes())
					}
					_ = pw.Close()
				}
				return
			}
		}
	}()

	return reader
}