package utils

import (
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
	client := &http.Client{Transport: NewTransport(context.Background(),
		WithLog(&logger.Logger{Logger: zap.New(core)}, zapcore.DebugLevel),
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
	for _, entry := range logs.All() {
		for k, v := range entry.ContextMap() {
			if s, ok := v.(http.Header); ok && strings.Contains(s.Get("Authorization"), "secret-token") {
				t.Errorf("log field %s leaks the token", k)
			}
		}
	}
	if logs.FilterMessage("http request").Len() != 1 {
		t.Errorf("want one request log, got %d", logs.FilterMessage("http request").Len())
	}
}
