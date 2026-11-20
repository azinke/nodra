package cli

import (
	"reflect"
	"testing"
)

func TestLocalPagesVariables(t *testing.T) {
	tests := []struct {
		value string
		want  map[string]string
	}{
		{
			value: "http://localhost:8080",
			want:  map[string]string{"CI_PAGES_URL": "http://localhost:8080/", "CI_PAGES_HOSTNAME": "localhost"},
		},
		{
			value: "https://example.test:8443/project/",
			want:  map[string]string{"CI_PAGES_URL": "https://example.test:8443/project/", "CI_PAGES_HOSTNAME": "example.test"},
		},
	}
	for _, test := range tests {
		got, err := localPagesVariables(test.value)
		if err != nil || !reflect.DeepEqual(got, test.want) {
			t.Errorf("localPagesVariables(%q) = %#v, %v; want %#v", test.value, got, err, test.want)
		}
	}
	for _, value := range []string{
		"", "/relative", "ftp://example.test", "http://user@example.test", "http://example.test/?q=x",
		"http://example.test/#fragment", "http://example.test/%2e%2e/",
	} {
		if _, err := localPagesVariables(value); err == nil {
			t.Errorf("accepted invalid Pages URL %q", value)
		}
	}
}
