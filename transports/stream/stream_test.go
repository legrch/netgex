package stream

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

func TestReadFrame(t *testing.T) {
	data, err := frame(hello{1, "v1"}, 1024)
	if err != nil {
		t.Fatal(err)
	}
	r := bytes.NewReader(data)
	if body, err := readFrame(r, 1024); err != nil || string(body) != `{"protocol":1,"version":"v1"}` {
		t.Errorf("%s %v", body, err)
	}
	if _, err := readFrame(r, 1024); !errors.Is(err, io.EOF) {
		t.Errorf("at the end: %v", err)
	}
	if _, err := readFrame(bytes.NewReader(data[:header]), 1024); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("cut: %v", err)
	}
	if _, err := readFrame(bytes.NewReader(data), 5); !errors.Is(err, errTooLong) {
		t.Errorf("over the limit: %v", err)
	}
	if _, err := frame(hello{1, "v1"}, 5); !errors.Is(err, errTooLong) {
		t.Errorf("over the limit: %v", err)
	}
}

func FuzzReadFrame(f *testing.F) {
	f.Add([]byte{0, 0, 0, 2, '{', '}'})
	f.Add([]byte{0, 0, 0, 0})
	f.Add([]byte{255, 255, 255, 255, 1})
	f.Add([]byte{0, 0, 0, 9, '{'})
	f.Add([]byte{0, 0})
	f.Fuzz(func(t *testing.T, data []byte) {
		const limit = 64
		body, err := readFrame(bytes.NewReader(data), limit)
		if err != nil {
			return
		}
		if len(body) == 0 || len(body) > limit || !bytes.HasPrefix(data[header:], body) {
			t.Errorf("readFrame(%v) = %v", data, body)
		}
		if fields, err := object(body); err == nil {
			_, _ = readHello(fields)
		}
	})
}
