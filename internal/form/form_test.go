package form_test

import (
	"net/textproto"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sphere/httpx/internal/form"
)

type level int8

type base struct {
	Page int `q:"page"`
}

type Tail struct {
	Cursor string `q:"cursor"`
}

type Unsupported struct {
	N map[string]string `q:"n"`
}

type hidden struct {
	Secret string `q:"secret"`
}

type target struct {
	base
	*Tail

	S     string    `q:"s"`
	B     bool      `q:"b"`
	I8    int8      `q:"i8"`
	U     uint      `q:"u"`
	U16   uint16    `q:"u16"`
	F32   float32   `q:"f32"`
	Level level     `q:"level"`
	Bytes []byte    `q:"bytes"`
	Time  time.Time `q:"time"`

	PS *string    `q:"ps"`
	PB *bool      `q:"pb"`
	PI *int       `q:"pi"`
	PT *time.Time `q:"pt"`

	Tags   []string `q:"tags"`
	Ints   []int    `q:"ints"`
	Levels []level  `q:"levels"`
	PInts  []*int   `q:"pints"`

	Default  string `q:",omitempty"`
	Dash     string `q:"-"`
	Empty    string `q:""`
	Untagged string
	JSONOnly string `json:"json_only"`
	Item     *base  `json:"item"`
	Kind     any    `protobuf_oneof:"kind"`
	private  string `q:"private"`
}

func TestDecodeStruct(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	tests := []struct {
		query string
		start target
		want  target
	}{
		{query: "s=a&s=b", want: target{S: "a"}},
		{query: "s=", start: target{S: "old"}, want: target{}},
		{query: "other=1", start: target{S: "old"}, want: target{S: "old"}},
		{query: "i8=-128&u=7&f32=1.5&level=3", want: target{I8: -128, U: 7, F32: 1.5, Level: 3}},
		{query: "i8=&u=&f32=&time=", start: target{I8: 1, U: 2, F32: 3, Time: at}, want: target{I8: 1, U: 2, F32: 3, Time: at}},
		{query: "bytes=a%00b", want: target{Bytes: []byte("a\x00b")}},
		{query: "time=2026-01-02T03:04:05Z", want: target{Time: at}},

		{query: "ps=&pb=", want: target{PS: new(""), PB: new(false)}},
		{query: "pi=&pt=", want: target{}},
		{query: "pi=4&pt=2026-01-02T03:04:05Z", want: target{PI: new(4), PT: new(at)}},

		{query: "tags=a&tags=b,c&tags=", want: target{Tags: []string{"a", "b,c", ""}}},
		{query: "ints=1&ints=&ints=3", start: target{Ints: []int{9}}, want: target{Ints: []int{9, 1, 0, 3}}},
		{query: "levels=1&levels=2", want: target{Levels: []level{1, 2}}},
		{query: "pints=1&pints=", want: target{PInts: []*int{new(1), nil}}},

		{query: "page=2", want: target{base: base{Page: 2}}},
		{query: "cursor=x", want: target{Tail: &Tail{Cursor: "x"}}},

		{query: "Default=x", want: target{Default: "x"}},
		{query: "Dash=1&-=1&Empty=1&Untagged=1&Item=1&item=1&Kind=1&kind=1&JSONOnly=1&json_only=1&private=1", start: target{private: "kept"}, want: target{private: "kept"}},

		// Not a syntax: these are names nothing is tagged with.
		{query: "tags[]=a&tags[0]=a&tags[99999999]=a&tags[=a&base.page=1&S=1", want: target{}},
	}
	d := form.NewDecoder("q", nil)
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			got := tt.start
			if err := d.Decode(&got, parse(t, tt.query)); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got  %+v\nwant %+v", got, tt.want)
			}
		})
	}
}

func TestDecodeKeyWithoutValues(t *testing.T) {
	got := target{S: "old", Tags: []string{"old"}}
	if err := form.NewDecoder("q", nil).Decode(&got, url.Values{"s": {}, "tags": {}}); err != nil {
		t.Fatal(err)
	}
	if got.S != "old" || len(got.Tags) != 1 {
		t.Errorf("got %+v, want it unchanged", got)
	}
}

func TestDecodeWritesThroughPointer(t *testing.T) {
	n := 1
	if err := form.NewDecoder("q", nil).Decode(&target{PI: &n}, url.Values{"pi": {"2"}}); err != nil || n != 2 {
		t.Errorf("n = %d, %v; want 2", n, err)
	}
}

func TestDecodeBool(t *testing.T) {
	d := form.NewDecoder("q", nil)
	for value, want := range map[string]bool{
		"1": true, "t": true, "true": true, "TRUE": true, "on": true, "yes": true, "ok": true,
		"": false, "0": false, "f": false, "false": false, "False": false, "off": false, "no": false,
	} {
		got := target{B: !want}
		if err := d.Decode(&got, url.Values{"b": {value}}); err != nil || got.B != want {
			t.Errorf("%q: got %v, %v; want %v", value, got.B, err, want)
		}
	}
}

func TestDecodeRejectsBadValues(t *testing.T) {
	d := form.NewDecoder("q", nil)
	for _, query := range []string{
		"i8=x", "i8=128", "i8=1.0", "i8=0x10", "i8=1_0", "u=-1", "u16=65536", "u16=0x10", "f32=x", "f32=3.5e38", "b=maybe", "time=yesterday", "pi=x", "page=x",
		"ints=1&ints=x", "ints=1,2",
	} {
		values := parse(t, query)
		err := d.Decode(new(target), values)
		if err == nil {
			t.Errorf("%s: no error", query)
			continue
		}
		for key := range values {
			if !strings.Contains(err.Error(), key) {
				t.Errorf("%s: error %q does not name the key", query, err)
			}
		}
	}
}

func TestDecodeUnsupportedField(t *testing.T) {
	type nested struct{ A int }
	d := form.NewDecoder("q", nil)
	for _, dst := range []any{
		&struct {
			N nested `q:"n"`
		}{},
		&struct {
			N []nested `q:"n"`
		}{},
		&struct {
			N map[string]string `q:"n"`
		}{},
		&struct {
			N [2]int `q:"n"`
		}{},
		&struct {
			N any `q:"n"`
		}{},
		&struct {
			N *nested `q:"n"`
		}{},
		&struct{ Unsupported }{},
	} {
		// The key is absent: a type that can never bind is not left for the
		// first request that sends it.
		if err := d.Decode(dst, url.Values{"other": {"1"}}); err == nil {
			t.Errorf("%T: no error", dst)
		}
	}
}

func TestDecodeEmbedded(t *testing.T) {
	d := form.NewDecoder("q", nil)

	t.Run("self", func(t *testing.T) {
		type Node struct {
			*Node
			X int `q:"x"`
		}
		var got Node
		if err := d.Decode(&got, url.Values{"x": {"1"}}); err != nil || got.X != 1 || got.Node != nil {
			t.Fatalf("got %+v, %v", got, err)
		}
	})

	// Sibling fields at every depth, so that no two may share an index path.
	t.Run("deep", func(t *testing.T) {
		type L4 struct {
			A4 int `q:"a4"`
			B4 int `q:"b4"`
		}
		type L3 struct {
			L4
			A3 int `q:"a3"`
			B3 int `q:"b3"`
		}
		type L2 struct {
			*L3
			A2 int `q:"a2"`
			B2 int `q:"b2"`
		}
		type L1 struct {
			L2
			A1 int `q:"a1"`
		}
		var got L1
		if err := d.Decode(&got, parse(t, "a1=1&a2=2&b2=3&a3=4&b3=5&a4=6&b4=7")); err != nil {
			t.Fatal(err)
		}
		if want := (L1{A1: 1, L2: L2{A2: 2, B2: 3, L3: &L3{A3: 4, B3: 5, L4: L4{A4: 6, B4: 7}}}}); !reflect.DeepEqual(got, want) {
			t.Errorf("got %+v %+v, want %+v %+v", got, got.L3, want, want.L3)
		}
	})

	t.Run("time", func(t *testing.T) {
		var got struct {
			time.Time `q:"at"`
		}
		if err := d.Decode(&got, parse(t, "at=2026-01-02T03:04:05Z")); err != nil || got.Year() != 2026 {
			t.Errorf("got %v, %v", got.Time, err)
		}
	})

	t.Run("unexported pointer", func(t *testing.T) {
		type outer struct{ *hidden }
		values := url.Values{"secret": {"x"}}
		if err := d.Decode(new(outer), values); err == nil {
			t.Error("nil pointer: no error, but it cannot be allocated")
		}
		got := outer{&hidden{}}
		if err := d.Decode(&got, values); err != nil || got.Secret != "x" {
			t.Errorf("allocated pointer: got %+v, %v", got.hidden, err)
		}
	})
}

func TestDecodeMap(t *testing.T) {
	d := form.NewDecoder("q", nil)
	values := url.Values{"a": {"1", "2"}, "b[0]": {"3"}, "none": {}}

	single := map[string]string{"a": "old", "c": "kept"}
	if err := d.Decode(&single, values); err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"a": "1", "b[0]": "3", "c": "kept"}; !reflect.DeepEqual(single, want) {
		t.Errorf("got %v, want %v", single, want)
	}

	multi := url.Values{"c": {"kept"}}
	if err := d.Decode(&multi, values); err != nil {
		t.Fatal(err)
	}
	a := multi["a"]
	if len(a) != 2 || a[0] != "1" || a[1] != "2" || multi.Get("b[0]") != "3" || multi.Get("c") != "kept" {
		t.Fatalf("got %v", multi)
	}
	a[0] = "changed"
	if values.Get("a") != "1" {
		t.Error("the decoded map shares its slices with the source")
	}
}

func TestDecodeTarget(t *testing.T) {
	d := form.NewDecoder("q", nil)
	values := url.Values{"page": {"3"}}

	var p *base
	if err := d.Decode(&p, values); err != nil || p == nil || p.Page != 3 {
		t.Errorf("pointer to a nil pointer: got %+v, %v", p, err)
	}
	for _, dst := range []any{nil, base{}, (*base)(nil), new(int), new([]string), new(map[string]int)} {
		if err := d.Decode(dst, values); err == nil {
			t.Errorf("%T: no error", dst)
		}
	}
}

func TestDecodeKeyFunc(t *testing.T) {
	d := form.NewDecoder("header", textproto.CanonicalMIMEHeaderKey)
	var got struct {
		ID string `header:"x-request-id"`
	}
	if err := d.Decode(&got, map[string][]string{"X-Request-Id": {"r1"}}); err != nil || got.ID != "r1" {
		t.Errorf("got %+v, %v", got, err)
	}
}

func TestDecodeConcurrently(t *testing.T) {
	d := form.NewDecoder("q", nil)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			var got target
			if err := d.Decode(&got, url.Values{"page": {"3"}}); err != nil || got.Page != 3 {
				t.Errorf("got %d, %v", got.Page, err)
			}
		})
	}
	wg.Wait()
}

func parse(t *testing.T, query string) url.Values {
	t.Helper()
	values, err := url.ParseQuery(query)
	if err != nil {
		t.Fatal(err)
	}
	return values
}
