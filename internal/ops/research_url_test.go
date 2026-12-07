package ops

import "testing"

func TestCanonicalResultURLRequiresTheReturnedURL(t *testing.T) {
	same := [][2]string{{"https://GitHub.com/org/app", "https://github.com/org/app"}, {"https://app.example", "https://app.example/"},
		{"https://app.example/#top", "https://app.example/"}}
	for _, p := range same {
		if canonicalResultURL(p[0]) != canonicalResultURL(p[1]) {
			t.Errorf("%s and %s should match", p[0], p[1])
		}
	}
	diff := [][2]string{{"https://github.com/org/app", "https://github.com/evil/app"}, {"https://github.com/org/app", "https://github.com/org/app/tree/x"},
		{"http://app.example/", "https://app.example/"}, {"https://u:p@app.example/", "https://app.example/"}}
	for _, p := range diff {
		if canonicalResultURL(p[0]) == canonicalResultURL(p[1]) {
			t.Errorf("%s must not match %s", p[0], p[1])
		}
	}
}
