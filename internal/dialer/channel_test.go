package dialer

import "testing"

// Channel is the single place that assembles the Asterisk dial string, so these
// cases pin the exact wire format for the trunk styles goivr is used with.
func TestConfigChannel(t *testing.T) {
	tests := []struct {
		name  string
		trunk string
		pre   string
		phone string
		want  string
	}{
		{
			name:  "no prefix keeps the plain trunk/phone form",
			trunk: "PJSIP/troncal_salida",
			phone: "5551234567",
			want:  "PJSIP/troncal_salida/5551234567",
		},
		{
			name:  "vicidial route prefix 69",
			trunk: "SIP/Concentratrunk3",
			pre:   "69",
			phone: "5551234567",
			want:  "SIP/Concentratrunk3/695551234567",
		},
		{
			name:  "prefix is normalised by applyDefaults",
			trunk: "SIP/Concentratrunk3",
			pre:   " 69 ",
			phone: "5551234567",
			want:  "SIP/Concentratrunk3/695551234567",
		},
		{
			name:  "pjsip trunk with prefix",
			trunk: "PJSIP/out",
			pre:   "0",
			phone: "600111222",
			want:  "PJSIP/out/0600111222",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{Trunk: tc.trunk, NumberPrefix: tc.pre}
			// applyDefaults is what every constructor path calls, so exercising
			// it here also covers the whitespace normalisation.
			cfg.applyDefaults()
			if got := cfg.Channel(tc.phone); got != tc.want {
				t.Fatalf("Channel(%q) = %q, want %q", tc.phone, got, tc.want)
			}
		})
	}
}

// A untouched Config (no applyDefaults call) must still compose the channel;
// Channel is a value method so it cannot depend on hidden state.
func TestConfigChannelWithoutDefaults(t *testing.T) {
	cfg := Config{Trunk: "SIP/trunk", NumberPrefix: "69"}
	if got, want := cfg.Channel("123"), "SIP/trunk/69123"; got != want {
		t.Fatalf("Channel = %q, want %q", got, want)
	}
}
