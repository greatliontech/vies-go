package vies

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func BenchmarkNormalizeVATNumber(b *testing.B) {
	b.Run("Canonical", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := NormalizeVATNumber(BE, "0417497106"); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("PrefixedCanonical", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := NormalizeVATNumber(BE, "BE0417497106"); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Formatted", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := NormalizeVATNumber(BE, "be 0417.497-106"); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkParseVATNumber(b *testing.B) {
	b.Run("Canonical", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, _, err := ParseVATNumber("BE0417497106"); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Formatted", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, _, err := ParseVATNumber("be 0417.497-106"); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkCheckVATCacheHit(b *testing.B) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, validCheckBody)
	}))
	defer srv.Close()

	c := New(WithBaseURL(srv.URL), WithoutRateLimit())
	ctx := context.Background()
	if _, err := c.CheckVAT(ctx, BE, "0417497106"); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := c.CheckVAT(ctx, BE, "0417497106"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCheckVATRoundTrip(b *testing.B) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, validCheckBody)
	}))
	defer srv.Close()

	c := New(WithBaseURL(srv.URL), WithoutRateLimit(), WithoutCache(), WithoutRetries())
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := c.CheckVAT(ctx, BE, "0417497106"); err != nil {
			b.Fatal(err)
		}
	}
}
