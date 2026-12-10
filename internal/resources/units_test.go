package resources

import (
	"errors"
	"testing"
)

func TestParseBytes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		in      string
		want    Bytes
		wantErr bool
	}{
		{"1024", 1024, false},
		{"512MiB", 512 * MiB, false},
		{"8GiB", 8 * GiB, false},
		{"16G", 16 * GiB, false},
		{"2Gi", 2 * GiB, false},
		{"1GB", 1_000_000_000, false},
		{"1.5GiB", GiB + GiB/2, false},
		{" 4 g ", 4 * GiB, false},
		{"1TiB", TiB, false},
		{"10kb", 10_000, false},
		{"7b", 7, false},
		{"", 0, true},
		{"abc", 0, true},
		{"-1GiB", 0, true},
		{"NaNGiB", 0, true},
		{"99999999999999TiB", 0, true},
	}

	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			t.Parallel()

			got, err := ParseBytes(tt.in)
			if tt.wantErr {
				if !errors.Is(err, ErrInvalidUnit) {
					t.Fatalf("want ErrInvalidUnit, got %v", err)
				}

				return
			}

			if err != nil || got != tt.want {
				t.Fatalf("ParseBytes(%q) = %d, %v; want %d", tt.in, got, err, tt.want)
			}
		})
	}
}

func TestBytesStringRoundTrip(t *testing.T) {
	t.Parallel()

	for _, b := range []Bytes{0, 1, 1023, KiB, 3 * MiB, 8 * GiB, 2 * TiB, GiB + 1} {
		got, err := ParseBytes(b.String())
		if err != nil || got != b {
			t.Errorf("round trip %d -> %q -> %d (%v)", b, b.String(), got, err)
		}
	}
}

func TestBytesText(t *testing.T) {
	t.Parallel()

	var b Bytes
	if err := b.UnmarshalText([]byte("2GiB")); err != nil || b != 2*GiB {
		t.Fatalf("got %v %v", b, err)
	}

	if err := b.UnmarshalText([]byte("nope")); err == nil {
		t.Fatal("want error")
	}

	txt, _ := (3 * MiB).MarshalText()
	if string(txt) != "3MiB" {
		t.Fatalf("got %s", txt)
	}
}

func TestParseCPU(t *testing.T) {
	t.Parallel()

	tests := []struct {
		in      string
		want    MilliCPU
		wantErr bool
	}{
		{"2", 2000, false}, {"0.5", 500, false}, {"500m", 500, false}, {"1.25", 1250, false},
		{"", 0, true}, {"x", 0, true}, {"-1", 0, true}, {"-5m", 0, true}, {"1e12", 0, true},
	}

	for _, tt := range tests {
		got, err := ParseCPU(tt.in)
		if (err != nil) != tt.wantErr || (!tt.wantErr && got != tt.want) {
			t.Errorf("ParseCPU(%q) = %d, %v", tt.in, got, err)
		}
	}
}

func TestMilliCPUText(t *testing.T) {
	t.Parallel()

	var c MilliCPU
	if err := c.UnmarshalText([]byte("1500m")); err != nil || c != 1500 {
		t.Fatalf("got %v %v", c, err)
	}

	if err := c.UnmarshalText([]byte("bad")); err == nil {
		t.Fatal("want error")
	}

	if txt, _ := c.MarshalText(); string(txt) != "1500m" {
		t.Fatalf("got %s", txt)
	}

	if Cores(2).String() != "2" {
		t.Fatal("whole cores should render without suffix")
	}
}

func TestSpecArithmetic(t *testing.T) {
	t.Parallel()

	a := Spec{CPU: Cores(4), Memory: 8 * GiB, Disk: 100 * GiB}
	b := Spec{CPU: Cores(1), Memory: 2 * GiB, Disk: 10 * GiB}

	if got := a.Sub(b).Add(b); got != a {
		t.Fatalf("add/sub not inverse: %+v", got)
	}

	if !a.Fits(b) || b.Fits(a) {
		t.Fatal("Fits wrong")
	}

	if !(Spec{}).IsZero() || a.IsZero() {
		t.Fatal("IsZero wrong")
	}

	if got := a.ScaleCPU(1.5).CPU; got != Cores(6) {
		t.Fatalf("ScaleCPU = %v", got)
	}
}

func FuzzParseBytes(f *testing.F) {
	for _, s := range []string{"1GiB", "512", "x", "-3", "1e3", "9999999999999999TiB", "  "} {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, in string) {
		b, err := ParseBytes(in)
		if err != nil {
			return
		}

		if b < 0 {
			t.Fatalf("negative result %d for %q", b, in)
		}
	})
}

func FuzzParseCPU(f *testing.F) {
	for _, s := range []string{"1", "500m", "0.25", "", "-1", "1e400"} {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, in string) {
		c, err := ParseCPU(in)
		if err == nil && c < 0 {
			t.Fatalf("negative cpu %d for %q", c, in)
		}
	})
}

func TestBytesHuman(t *testing.T) {
	t.Parallel()

	for in, want := range map[Bytes]string{
		31691784 * KiB: "30.2GiB",
		15289592 * KiB: "14.6GiB",
		512 * MiB:      "512MiB",
		2 * TiB:        "2TiB",
		6 * GiB:        "6GiB",
		1536 * MiB:     "1.5GiB",
		100:            "100B",
		0:              "0B",
	} {
		if got := in.Human(); got != want {
			t.Errorf("Human(%d) = %q, want %q", int64(in), got, want)
		}
	}
}

func TestSpecHuman(t *testing.T) {
	t.Parallel()

	s := Spec{CPU: 750, Memory: 7 * GiB, Disk: 13260560 * KiB}
	if got, want := s.Human(), "cpu=750m memory=7GiB disk=12.6GiB"; got != want {
		t.Fatalf("Human() = %q, want %q", got, want)
	}
}
