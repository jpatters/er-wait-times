package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// workflowJSON is a verbatim sample of the site's payload. It is a raw literal
// rather than a marshalled struct so that a regression in a json tag or in the
// nesting the parser relies on fails here instead of silently matching itself.
//
// The parser reads eight table children, of which it uses indexes 1, 2, 3, 4, 5
// and 7, and reads the value out of each child's second or third sub-cell.
const workflowJSON = `{"data":[{"type":"TableV2","children":[
  {},
  {"children":[{},{"data":{"text":"7"}}]},
  {"children":[{},{"data":{"text":"3"}},{"data":{"text":"1-2 hours"}}]},
  {"children":[{},{"data":{"text":"2"}},{"data":{"text":"2-3 hours"}}]},
  {"children":[{},{"data":{"text":"1"}},{"data":{"text":"3-4 hours"}}]},
  {"children":[{},{"data":{"text":"4"}}]},
  {},
  {"children":[{},{"data":{"text":"14"}}]}
]}]}`

// expectedResponse is what workflowJSON must parse into. Time is excluded
// because it is stamped at parse time.
func expectedResponse() Response {
	return Response{
		Location:                "QEH",
		PatientsInWaitingRoom:   7,
		MostUrgentCount:         3,
		MostUrgentTime:          "1-2 hours",
		MostUrgentTimeMax:       2,
		UrgentCount:             2,
		UrgentTime:              "2-3 hours",
		UrgentTimeMax:           3,
		LessThanUrgentCount:     1,
		LessThanUrgentTime:      "3-4 hours",
		LessThanUrgentTimeMax:   4,
		PatientsBeingTreated:    4,
		TotalPatients:           14,
		PatientsWaitingTransfer: 3,
	}
}

// serveWorkflow points the collector at a stub server and returns its URL, so
// tests can aim a redirect at something local instead of a live host.
func serveWorkflow(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	original := endpoint
	endpoint = server.URL
	t.Cleanup(func() { endpoint = original })
	return server.URL
}

// challenge responds the way the bot manager does when it decides to block.
func challenge(location string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", location)
		w.WriteHeader(http.StatusFound)
		io.WriteString(w, "<html>stormcaster</html>")
	}
}

// useBrowser substitutes the headless-browser fallback for the duration of a test.
func useBrowser(t *testing.T, fetch func(string) ([]byte, error)) {
	t.Helper()
	original := fetchViaBrowser
	fetchViaBrowser = fetch
	t.Cleanup(func() { fetchViaBrowser = original })
}

// useHelperCommand substitutes the helper executable and records the argument
// it was invoked with, so tests can prove the location is actually forwarded.
func useHelperCommand(t *testing.T, helper string) *string {
	t.Helper()
	var received string
	original := helperCommand
	helperCommand = func(location string) *exec.Cmd {
		received = location
		return exec.Command(helper, location)
	}
	t.Cleanup(func() { helperCommand = original })
	return &received
}

func writeHelper(t *testing.T, script string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "helper.sh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatalf("writing helper: %v", err)
	}
	return path
}

func TestRecordStoresOnlyTheLocationsThatWereFetched(t *testing.T) {
	fetch := func(location string) (*Response, error) {
		if location == "QEH" {
			return nil, errors.New("blocked by the site")
		}
		return &Response{Location: location, TotalPatients: 12}, nil
	}
	var stored []Response
	insert := func(r *Response) error {
		stored = append(stored, *r)
		return nil
	}

	record([]string{"QEH", "PCH"}, fetch, insert)

	want := []Response{{Location: "PCH", TotalPatients: 12}}
	if !reflect.DeepEqual(stored, want) {
		t.Errorf("stored %+v, want %+v", stored, want)
	}
}

func TestRecordKeepsGoingWhenAnInsertFails(t *testing.T) {
	fetch := func(location string) (*Response, error) {
		return &Response{Location: location}, nil
	}
	var attempted []string
	insert := func(r *Response) error {
		attempted = append(attempted, r.Location)
		if r.Location == "QEH" {
			return errors.New("database is down")
		}
		return nil
	}

	record([]string{"QEH", "PCH"}, fetch, insert)

	want := []string{"QEH", "PCH"}
	if !reflect.DeepEqual(attempted, want) {
		t.Errorf("attempted inserts %v, want %v", attempted, want)
	}
}

func TestFetchReadsWaitTimesFromTheApiWhenTheServerAllowsIt(t *testing.T) {
	serveWorkflow(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, workflowJSON)
	})
	useBrowser(t, func(string) ([]byte, error) {
		t.Error("browser helper used even though the api answered directly")
		return nil, nil
	})

	got, err := fetch("QEH")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}

	want := expectedResponse()
	got.Time = ""
	if !reflect.DeepEqual(*got, want) {
		t.Errorf("got %+v, want %+v", *got, want)
	}
}

func TestFetchSendsAPostThatNamesTheLocationItWasAskedFor(t *testing.T) {
	type captured struct {
		method, contentType, userAgent, accept, body string
	}
	seen := make(chan captured, 1)
	serveWorkflow(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		seen <- captured{
			method:      r.Method,
			contentType: r.Header.Get("Content-Type"),
			userAgent:   r.Header.Get("User-Agent"),
			accept:      r.Header.Get("Accept"),
			body:        string(body),
		}
		io.WriteString(w, workflowJSON)
	})

	if _, err := fetch("QEH"); err != nil {
		t.Fatalf("fetch: %v", err)
	}

	got := <-seen
	if got.method != http.MethodPost {
		t.Errorf("method = %s, want POST", got.method)
	}
	if got.contentType != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got.contentType)
	}
	if got.userAgent == "" || strings.Contains(got.userAgent, "Go-http-client") {
		t.Errorf("User-Agent = %q, want a non-default identifying agent", got.userAgent)
	}
	if got.accept == "" {
		t.Error("Accept header not sent")
	}
	if !strings.Contains(got.body, `"appName":"ERWaitTimes_QEH"`) {
		t.Errorf("request body %q does not request the QEH service", got.body)
	}
}

func TestFetchDoesNotChaseTheChallengeRedirect(t *testing.T) {
	requests := 0
	var self string
	self = serveWorkflow(t, func(w http.ResponseWriter, r *http.Request) {
		requests++
		challenge(self+"/challenge")(w, r)
	})
	useBrowser(t, func(string) ([]byte, error) { return []byte(workflowJSON), nil })

	if _, err := fetch("QEH"); err != nil {
		t.Fatalf("fetch: %v", err)
	}

	if requests != 1 {
		t.Errorf("site received %d requests, want 1: the collector must not follow the challenge redirect", requests)
	}
}

func TestFetchFallsBackToTheBrowserWheneverTheApiIsBlocked(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"302 challenge", http.StatusFound, "<html>stormcaster</html>"},
		{"403 forbidden", http.StatusForbidden, "<html>denied</html>"},
		{"405 method not allowed", http.StatusMethodNotAllowed, ""},
		{"200 with a challenge page", http.StatusOK, "<html>perfdrive</html>"},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			var self string
			self = serveWorkflow(t, func(w http.ResponseWriter, r *http.Request) {
				if test.status == http.StatusFound {
					w.Header().Set("Location", self+"/challenge")
				}
				w.WriteHeader(test.status)
				io.WriteString(w, test.body)
			})

			var askedFor string
			useBrowser(t, func(location string) ([]byte, error) {
				askedFor = location
				return []byte(workflowJSON), nil
			})

			got, err := fetch("QEH")
			if err != nil {
				t.Fatalf("fetch: %v", err)
			}
			if askedFor != "QEH" {
				t.Errorf("browser asked for %q, want QEH", askedFor)
			}
			if got.Location != "QEH" {
				t.Errorf("Location = %q, want QEH", got.Location)
			}
			if got.TotalPatients != 14 {
				t.Errorf("TotalPatients = %d, want 14", got.TotalPatients)
			}
		})
	}
}

func TestFetchReportsAnErrorOnlyWhenTheBrowserAlsoFails(t *testing.T) {
	var self string
	self = serveWorkflow(t, func(w http.ResponseWriter, r *http.Request) {
		challenge(self+"/challenge")(w, r)
	})

	var browserAttempted bool
	useBrowser(t, func(string) ([]byte, error) {
		browserAttempted = true
		return nil, errors.New("challenge did not clear")
	})

	got, err := fetch("QEH")

	if !browserAttempted {
		t.Error("browser fallback was never attempted")
	}
	if err == nil {
		t.Fatalf("expected an error when both paths are blocked, got %+v", got)
	}
	if got != nil {
		t.Errorf("expected no response when blocked, got %+v", got)
	}
}

func TestFetchRunsTheHelperProcessAndParsesItsOutput(t *testing.T) {
	envelope := `{"ok":true,"status":200,"error":"","body":` + workflowJSON + `}`
	helper := writeHelper(t, "cat <<'EOF'\n"+envelope+"\nEOF\n")
	received := useHelperCommand(t, helper)

	got, err := fetchViaBrowserHelper("QEH")
	if err != nil {
		t.Fatalf("helper: %v", err)
	}

	if *received != "QEH" {
		t.Errorf("helper invoked with %q, want QEH", *received)
	}
	if string(got) != workflowJSON {
		t.Errorf("helper returned\n%s\nwant the untouched workflow body\n%s", got, workflowJSON)
	}

	// The body the helper hands back must parse into the same row. The helper
	// does not know which location it answered for, so Location stays empty.
	parsed, err := parseWorkflow(got)
	if err != nil {
		t.Fatalf("parsing helper body: %v", err)
	}
	parsed.Time = ""
	want := expectedResponse()
	want.Location = ""
	if !reflect.DeepEqual(*parsed, want) {
		t.Errorf("parsed helper body %+v, want %+v", *parsed, want)
	}
}

func TestHelperFailureSurfacesStderr(t *testing.T) {
	helper := writeHelper(t, "echo 'chromium not found' >&2\nexit 1\n")
	useHelperCommand(t, helper)

	_, err := fetchViaBrowserHelper("QEH")

	if err == nil {
		t.Fatal("expected an error when the helper exits non-zero")
	}
	if !strings.Contains(err.Error(), "chromium not found") {
		t.Errorf("error %q does not include the helper's stderr", err)
	}
}

func TestHelperMalformedOutputIsAnError(t *testing.T) {
	helper := writeHelper(t, "echo 'not json at all'\n")
	useHelperCommand(t, helper)

	_, err := fetchViaBrowserHelper("QEH")

	if err == nil {
		t.Fatal("expected an error when the helper prints malformed output")
	}
}

func TestHelperReportsWhenItCouldNotClearTheChallenge(t *testing.T) {
	helper := writeHelper(t, `cat <<'EOF'
{"ok":false,"status":302,"error":"challenge did not clear","body":null}
EOF
`)
	useHelperCommand(t, helper)

	_, err := fetchViaBrowserHelper("QEH")

	if err == nil {
		t.Fatal("expected an error when the helper reports a challenge")
	}
	if !strings.Contains(err.Error(), "challenge did not clear") {
		t.Errorf("error %q does not include the helper's reason", err)
	}
}

func TestFetchRejectsAnUnidentifiableResponseBody(t *testing.T) {
	// A 200 that parses as JSON but carries no TableV2 row must not be stored:
	// otherwise the collector writes a row of zeroes.
	serveWorkflow(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"data":[]}`)
	})
	useBrowser(t, func(string) ([]byte, error) {
		return nil, errors.New("challenge did not clear")
	})

	got, err := fetch("QEH")

	if err == nil {
		t.Fatalf("expected an error for a response with no wait-time table, got %+v", got)
	}
}

func TestParseWorkflowRejectsATruncatedTable(t *testing.T) {
	// A partially rendered table must produce an error, not a panic and not a
	// row of zeroes.
	_, err := parseWorkflow([]byte(`{"data":[{"type":"TableV2","children":[]}]}`))

	if err == nil {
		t.Fatal("expected an error for a truncated wait-time table")
	}
}

func TestParseWorkflowRejectsATableWithMissingCells(t *testing.T) {
	_, err := parseWorkflow([]byte(
		`{"data":[{"type":"TableV2","children":[{},{},{},{},{},{},{},{"children":[]}]}]}`))

	if err == nil {
		t.Fatal("expected an error for a table whose rows have no cells")
	}
}

func TestSelectLocationsDefaultsToEveryLocation(t *testing.T) {
	got, err := selectLocations(nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []string{"QEH", "PCH"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestSelectLocationsUsesOnlyTheLocationsNamed(t *testing.T) {
	got, err := selectLocations([]string{"PCH"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []string{"PCH"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestSelectLocationsRejectsAnUnknownLocation(t *testing.T) {
	if _, err := selectLocations([]string{"QEH", "XYZ"}); err == nil {
		t.Error("expected an error for an unknown location")
	}
}
