package fanout

import (
	"os"
	"testing"
	"time"
)

func TestEnvInt(t *testing.T) {
	const key = "TEST_FANOUT_ENV_INT"

	tests := []struct {
		name string
		set  bool
		val  string
		def  int
		want int
	}{
		{"unset uses default", false, "", 7, 7},
		{"empty uses default", true, "", 7, 7},
		{"valid positive", true, "42", 7, 42},
		{"valid with whitespace", true, " 15 ", 7, 15},
		{"zero uses default", true, "0", 7, 7},
		{"negative uses default", true, "-3", 7, 7},
		{"invalid uses default", true, "abc", 7, 7},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.set {
				t.Setenv(key, tc.val)
			} else {
				_ = os.Unsetenv(key)
			}
			if got := envInt(key, tc.def); got != tc.want {
				t.Errorf("envInt(%q, %d) with %q = %d, want %d", key, tc.def, tc.val, got, tc.want)
			}
		})
	}
}

func TestEnvDurationMs(t *testing.T) {
	const key = "TEST_FANOUT_ENV_DUR_MS"
	def := 30 * time.Second

	tests := []struct {
		name string
		set  bool
		val  string
		want time.Duration
	}{
		{"unset uses default", false, "", def},
		{"empty uses default", true, "", def},
		{"valid positive", true, "1500", 1500 * time.Millisecond},
		{"valid with whitespace", true, " 250 ", 250 * time.Millisecond},
		{"zero uses default", true, "0", def},
		{"negative uses default", true, "-100", def},
		{"invalid uses default", true, "not-a-number", def},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.set {
				t.Setenv(key, tc.val)
			} else {
				_ = os.Unsetenv(key)
			}
			if got := envDurationMs(key, def); got != tc.want {
				t.Errorf("envDurationMs(%q, %v) with %q = %v, want %v", key, def, tc.val, got, tc.want)
			}
		})
	}
}

func TestConsumerName(t *testing.T) {
	t.Run("explicit CONSUMER_NAME", func(t *testing.T) {
		t.Setenv("CONSUMER_NAME", "fanout-custom")
		if got := consumerName("fanout-1"); got != "fanout-custom" {
			t.Errorf("consumerName() = %q, want %q", got, "fanout-custom")
		}
	})

	t.Run("unset falls back to hostname or fallback", func(t *testing.T) {
		t.Setenv("CONSUMER_NAME", "")
		got := consumerName("fanout-1")
		if host, err := os.Hostname(); err == nil && host != "" {
			if got != host {
				t.Errorf("consumerName() = %q, want hostname %q", got, host)
			}
		} else if got != "fanout-1" {
			t.Errorf("consumerName() = %q, want fallback %q", got, "fanout-1")
		}
	})
}
