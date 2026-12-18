package gui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Waddah0-0/gemini-pc-mcp/internal/config"
	"github.com/Waddah0-0/gemini-pc-mcp/internal/platform"
	"github.com/Waddah0-0/gemini-pc-mcp/internal/policy"
	"github.com/Waddah0-0/gemini-pc-mcp/pkg/tools"
)

type captureTestPlatform struct {
	platform.Platform
	result     *platform.ScreenCaptureResult
	captureErr error
}

func (p captureTestPlatform) CaptureScreen(context.Context, platform.ScreenCaptureOptions) (*platform.ScreenCaptureResult, error) {
	return p.result, p.captureErr
}

func testJPEG(t *testing.T) []byte {
	t.Helper()
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 2, 2)), nil); err != nil {
		t.Fatal(err)
	}
	return encoded.Bytes()
}

func TestScreenCaptureContentPreservesMetadataAndOptionalFields(t *testing.T) {
	jpeg := testJPEG(t)
	imagePath := "/tmp/gemini-pc-screen-test.jpg"
	res := &platform.ScreenCaptureResult{
		JPEG:         jpeg,
		MIMEType:     "image/jpeg",
		ImageWidth:   640,
		ImageHeight:  480,
		OriginX:      10,
		OriginY:      20,
		SourceWidth:  1280,
		SourceHeight: 960,
		ScaleX:       2,
		ScaleY:       2,
	}
	content, err := screenCaptureContent(res, imagePath, "Settings\nNetwork", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(content) != 2 {
		t.Fatalf("got %d content blocks, want image and metadata", len(content))
	}
	imageContent, ok := content[0].(*mcp.ImageContent)
	if !ok {
		t.Fatalf("first content block should be an image, got %#v", content[0])
	}
	if imageContent.MIMEType != "image/jpeg" || !bytes.Equal(imageContent.Data, jpeg) {
		t.Fatalf("image block did not preserve JPEG content: mime=%q data=%v", imageContent.MIMEType, imageContent.Data)
	}
	metadataContent, ok := content[1].(*mcp.TextContent)
	if !ok {
		t.Fatalf("second content block should be metadata text, got %#v", content[1])
	}
	var metadata map[string]any
	if err := json.Unmarshal([]byte(metadataContent.Text), &metadata); err != nil {
		t.Fatalf("decode metadata: %v", err)
	}
	for key, want := range map[string]float64{
		"image_width": 640, "image_height": 480, "origin_x": 10, "origin_y": 20,
		"source_width": 1280, "source_height": 960, "scale_x": 2, "scale_y": 2,
	} {
		if got, ok := metadata[key].(float64); !ok || got != want {
			t.Errorf("metadata[%q] = %v, want %v", key, metadata[key], want)
		}
	}
	if metadata["screenshot_path"] != imagePath || metadata["ocr_text"] != "Settings\nNetwork" {
		t.Fatalf("optional metadata missing: %#v", metadata)
	}

	wire, err := json.Marshal(&mcp.CallToolResult{Content: content})
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Content []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Data     []byte `json:"data"`
			MIMEType string `json:"mimeType"`
		} `json:"content"`
	}
	if err := json.Unmarshal(wire, &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Content) != 2 {
		t.Fatalf("wire result has %d content blocks, want image and metadata", len(result.Content))
	}
	if result.Content[0].Type != "image" || result.Content[0].MIMEType != "image/jpeg" || !bytes.Equal(result.Content[0].Data, jpeg) {
		t.Fatalf("wire result should preserve the image block, got %#v", result.Content[0])
	}
	if result.Content[1].Type != "text" || !strings.Contains(result.Content[1].Text, `"screenshot_path":"`+imagePath+`"`) ||
		!strings.Contains(result.Content[1].Text, `"ocr_text":"Settings\nNetwork"`) {
		t.Fatalf("wire result should include optional metadata, got %#v", result.Content[1])
	}
}

func TestScreenCaptureContentReportsOCRErrors(t *testing.T) {
	content, err := screenCaptureContent(&platform.ScreenCaptureResult{
		JPEG:     testJPEG(t),
		MIMEType: "image/jpeg",
	}, "/tmp/capture.jpg", "", errors.New("Tesseract OCR unavailable"))
	if err != nil {
		t.Fatal(err)
	}
	text, ok := content[1].(*mcp.TextContent)
	if !ok || !strings.Contains(text.Text, `"ocr_error":"Tesseract OCR unavailable"`) {
		t.Fatalf("OCR failure should be explicit in the tool response, got %#v", content[1])
	}
}

func TestRecognizeScreenTextReportsMissingTesseract(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	_, err := recognizeScreenText(t.Context(), testJPEG(t))
	if err == nil || !strings.Contains(err.Error(), "Tesseract OCR unavailable") {
		t.Fatalf("expected a clear missing-Tesseract error, got %v", err)
	}
}

func TestSaveScreenCaptureTempFileBlockedInReadOnlyProfile(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Policy.Profile = config.ProfileReadOnly
	cfg.Policy.AuditLogPath = ""
	pol, err := policy.New(cfg.Policy)
	if err != nil {
		t.Fatal(err)
	}
	defer pol.Close()

	if _, err := saveScreenCaptureTempFile(tools.Dependencies{Policy: pol}, testJPEG(t)); !errors.Is(err, policy.ErrPathDenied) {
		t.Fatalf("readonly profile should reject screenshot writes, got %v", err)
	}
}

func TestScreenCaptureReturnsImageBlockOverMCP(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	cfg := config.DefaultConfig()
	cfg.Policy.AuditLogPath = ""
	pol, err := policy.New(cfg.Policy)
	if err != nil {
		t.Fatal(err)
	}
	defer pol.Close()

	jpeg := testJPEG(t)
	srv := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "1.0.0"}, nil)
	registerScreenCapture(srv, tools.Dependencies{
		Policy: pol,
		Platform: captureTestPlatform{result: &platform.ScreenCaptureResult{
			JPEG:     jpeg,
			MIMEType: "image/jpeg",
		}},
	}, &captureState{})

	handler := mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{Stateless: true},
	)
	httpServer := httptest.NewServer(handler)
	defer httpServer.Close()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: httpServer.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "screen_capture",
		Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("screen_capture returned an error: %#v", result)
	}
	if len(result.Content) != 2 {
		t.Fatalf("MCP response has %d content blocks, want image and metadata", len(result.Content))
	}
	imageContent, ok := result.Content[0].(*mcp.ImageContent)
	if !ok {
		t.Fatalf("first MCP response block is %T, want *mcp.ImageContent", result.Content[0])
	}
	if imageContent.MIMEType != "image/jpeg" || !bytes.Equal(imageContent.Data, jpeg) {
		t.Fatalf("MCP image block changed in transit: mime=%q data=%v", imageContent.MIMEType, imageContent.Data)
	}
	metadataContent, ok := result.Content[1].(*mcp.TextContent)
	if !ok {
		t.Fatalf("second MCP response block is %T, want *mcp.TextContent", result.Content[1])
	}
	var metadata map[string]any
	if err := json.Unmarshal([]byte(metadataContent.Text), &metadata); err != nil {
		t.Fatalf("decode MCP screenshot metadata: %v", err)
	}
	if metadata["image_width"] != float64(0) || metadata["mime_type"] != "image/jpeg" {
		t.Fatalf("MCP metadata did not preserve screenshot metadata: %#v", metadata)
	}
	if _, ok := metadata["screenshot_path"]; ok {
		t.Fatalf("default screenshot unexpectedly wrote a temporary file: %#v", metadata)
	}

	t.Setenv("PATH", t.TempDir())
	result, err = session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "screen_capture",
		Arguments: map[string]any{"save_temp": true, "ocr": true},
	})
	if err != nil || result.IsError {
		t.Fatalf("opt-in screenshot save failed: err=%v result=%#v", err, result)
	}
	var savedMetadata map[string]any
	if err := json.Unmarshal([]byte(result.Content[1].(*mcp.TextContent).Text), &savedMetadata); err != nil {
		t.Fatal(err)
	}
	path, ok := savedMetadata["screenshot_path"].(string)
	if !ok || path == "" {
		t.Fatalf("save_temp did not return a path: %#v", savedMetadata)
	}
	defer os.Remove(path)
	if savedJPEG, err := os.ReadFile(path); err != nil || !bytes.Equal(savedJPEG, jpeg) {
		t.Fatalf("temporary screenshot file does not contain the captured JPEG: %v", err)
	}
	if savedMetadata["ocr_error"] == nil {
		t.Fatalf("ocr=true without Tesseract should report an explicit error: %#v", savedMetadata)
	}
}

func TestGUIBatchPreservesSummaryWhenCaptureFails(t *testing.T) {
	result := callGUIBatch(t, captureTestPlatform{captureErr: errors.New("capture failed")}, map[string]any{
		"actions":       []any{map[string]any{"type": "sleep", "ms": 1}},
		"capture_after": true,
	})
	if result.IsError {
		t.Fatalf("gui_batch should preserve a successful action summary when capture fails: %#v", result)
	}
	if len(result.Content) != 1 {
		t.Fatalf("got %d content blocks, want the summary", len(result.Content))
	}
	summaryContent, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("summary content is %T, want *mcp.TextContent", result.Content[0])
	}
	var summary map[string]any
	if err := json.Unmarshal([]byte(summaryContent.Text), &summary); err != nil {
		t.Fatal(err)
	}
	if summary["steps_executed"] != float64(1) || summary["capture_error"] != "capture failed" {
		t.Fatalf("batch summary did not retain action and capture status: %#v", summary)
	}
}

func TestGUIBatchIncludesCaptureMappingMetadata(t *testing.T) {
	jpeg := testJPEG(t)
	result := callGUIBatch(t, captureTestPlatform{result: &platform.ScreenCaptureResult{
		JPEG:         jpeg,
		MIMEType:     "image/jpeg",
		ImageWidth:   640,
		ImageHeight:  480,
		OriginX:      12,
		OriginY:      34,
		SourceWidth:  1280,
		SourceHeight: 960,
		ScaleX:       2,
		ScaleY:       2,
	}}, map[string]any{
		"actions":       []any{map[string]any{"type": "sleep", "ms": 1}},
		"capture_after": true,
	})
	if result.IsError || len(result.Content) != 2 {
		t.Fatalf("gui_batch capture response is invalid: %#v", result)
	}
	summaryContent, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("summary content is %T, want *mcp.TextContent", result.Content[0])
	}
	var summary struct {
		Capture *platform.ScreenCaptureResult `json:"capture"`
	}
	if err := json.Unmarshal([]byte(summaryContent.Text), &summary); err != nil {
		t.Fatal(err)
	}
	if summary.Capture == nil ||
		summary.Capture.ImageWidth != 640 ||
		summary.Capture.OriginX != 12 ||
		summary.Capture.OriginY != 34 ||
		summary.Capture.ScaleX != 2 ||
		summary.Capture.ScaleY != 2 {
		t.Fatalf("gui_batch summary lost capture mapping metadata: %#v", summary.Capture)
	}
	if _, ok := result.Content[1].(*mcp.ImageContent); !ok {
		t.Fatalf("capture content is %T, want *mcp.ImageContent", result.Content[1])
	}
}

func callGUIBatch(t *testing.T, capture captureTestPlatform, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cfg := config.DefaultConfig()
	cfg.Policy.AuditLogPath = ""
	pol, err := policy.New(cfg.Policy)
	if err != nil {
		t.Fatal(err)
	}
	defer pol.Close()

	srv := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "1.0.0"}, nil)
	registerGUIBatch(srv, tools.Dependencies{Policy: pol, Platform: capture}, &captureState{})
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, serverTransport, nil); err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "gui_batch", Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	return result
}
