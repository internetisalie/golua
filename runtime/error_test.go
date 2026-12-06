package runtime

import (
	"errors"
	"reflect"
	"testing"
)

func TestAsError(t *testing.T) {
	tests := []struct {
		name      string
		arg       error
		wantRtErr *Error
		wantOk    bool
	}{
		{
			name:      "nil",
			arg:       nil,
			wantRtErr: nil,
			wantOk:    false,
		},
		{
			name:      "*Error",
			arg:       NewError(StringValue("hello")),
			wantRtErr: NewError(StringValue("hello")),
			wantOk:    true,
		},
		{
			name:      "string error",
			arg:       errors.New("hello"),
			wantRtErr: nil,
			wantOk:    false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotRtErr, gotOk := AsError(tt.arg)
			if !reflect.DeepEqual(gotRtErr, tt.wantRtErr) {
				t.Errorf("AsError() gotRtErr = %v, want %v", gotRtErr, tt.wantRtErr)
			}
			if gotOk != tt.wantOk {
				t.Errorf("AsError() gotOk = %v, want %v", gotOk, tt.wantOk)
			}
		})
	}
}

func TestToError(t *testing.T) {
	errHello := errors.New("hello")
	errHi := errors.New("hi")
	tests := []struct {
		name string
		arg  error
		want *Error
	}{
		{
			name: "nil",
			arg:  nil,
			want: nil,
		},
		{
			name: "nil *Error",
			arg:  (*Error)(nil),
			want: nil,
		},
		{
			name: "non nil *Error",
			arg:  errHello,
			want: &Error{message: StringValue("hello"), cause: errHello},
		},
		{
			name: "string error",
			arg:  errHi,
			want: &Error{message: StringValue("hi"), cause: errHi},
		},
		// TODO: Add test cases.
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ToError(tt.arg)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("ToError() = %v, want %v", got, tt.want)
			}
			if tt.want != nil && !errors.Is(got, tt.arg) {
				t.Errorf("errors.Is(%v, %v) = false, want true", got, tt.arg)
			}
		})
	}
}
