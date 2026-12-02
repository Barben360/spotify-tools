package utils

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Barben360/spotify-tools/app/services/logger"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestTransportRedactsCredentialsAndKeepsRequest(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
	}))
	defer srv.Close()

	core, logs := observer.New(zapcore.DebugLevel)
	var encoded bytes.Buffer
	jsonCore := zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), zapcore.AddSync(&encoded), zapcore.DebugLevel)
	client := &http.Client{Transport: NewTransport(context.Background(),
		WithLog(&logger.Logger{Logger: zap.New(zapcore.NewTee(core, jsonCore))}, zapcore.DebugLevel),
		WithReqTransformer(func(r *http.Request) { r.Header.Set("Authorization", "Bearer secret-token") }),
	)}
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if gotAuth != "Bearer secret-token" {
		t.Errorf("server got Authorization %q, want the token", gotAuth)
	}
	if req.Header.Get("Authorization") != "" {
		t.Error("the caller's request was modified")
	}
	if strings.Contains(encoded.String(), "secret-token") {
		t.Errorf("logs leak the token: %s", encoded.String())
	}
	if !strings.Contains(encoded.String(), "REDACTED") {
		t.Errorf("logs do not show the redacted header: %s", encoded.String())
	}
	if logs.FilterMessage("http request").Len() != 1 {
		t.Errorf("want one request log, got %d", logs.FilterMessage("http request").Len())
	}
}
