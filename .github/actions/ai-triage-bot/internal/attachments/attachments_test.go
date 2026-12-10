package attachments

import (
	"net/http"
	"net/url"
	"testing"
)

func TestAttachmentRedirectPolicy(t *testing.T) {
	for _, location := range []string{"http://github.com/asset", "https://example.com/asset", "https://github.com:8080/asset", "https://other@github.com/asset"} {
		target, err := url.Parse(location)
		if err != nil {
			t.Fatal(err)
		}
		if err := checkRedirect(&http.Request{URL: target}, nil); err == nil {
			t.Errorf("allowed redirect to %s", location)
		}
	}
	target, err := url.Parse("https://user-images.githubusercontent.com/attachment")
	if err != nil {
		t.Fatal(err)
	}
	if err := checkRedirect(&http.Request{URL: target}, nil); err != nil {
		t.Fatal(err)
	}
}
