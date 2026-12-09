package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWindowsLoopbackReadiness(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusInternalServerError, http.StatusOK, http.StatusFound} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/" {
				t.Error("the probe consumed the browser sign-in URL")
			}
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(status)
		}))
		err := loopbackTest(strings.Replace(server.URL, "127.0.0.1", "lab.localhost", 1) + "/bootstrap?t=fixture")
		server.Close()
		if (err == nil) != (status == http.StatusUnauthorized) {
			t.Fatalf("status %d returned %v", status, err)
		}
	}
}
