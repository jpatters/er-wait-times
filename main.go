package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/jpatters/er-wait-times/migrate"
	_ "github.com/lib/pq"
)

var endpoint = "https://wdf.princeedwardisland.ca/api/workflow"
var locations = []string{
	"QEH",
	"PCH",
}

// userAgent identifies this collector to the site. The bot manager challenges
// Go's default "Go-http-client" agent outright, and naming ourselves with a
// contact URL is also the thing to do when polling someone else's server.
var userAgent = "er-wait-times/1.0 (+https://github.com/jpatters/er-wait-times)"

// helperCommand starts the headless-browser helper, which clears the site's
// JavaScript challenge and returns the workflow JSON for one location.
var helperCommand = func(location string) *exec.Cmd {
	return exec.Command("node", "scraper/browser.js", location)
}

// fetchViaBrowser retrieves a location's wait times through the browser helper.
// It is a variable so tests can stand in for the real browser.
var fetchViaBrowser = func(location string) ([]byte, error) {
	return fetchViaBrowserHelper(location)
}

var db *sqlx.DB
var (
	dbHost     = os.Getenv("DB_HOST")
	dbUser     = os.Getenv("DB_USER")
	dbPassword = os.Getenv("DB_PASSWORD")
	dbName     = os.Getenv("DB_NAME")
	dbOptions  = os.Getenv("DB_OPTIONS")
)

func main() {
	selected, err := selectLocations(os.Args[1:])
	if err != nil {
		log.Fatalln(err)
	}

	db, err = sqlx.Connect("postgres", fmt.Sprintf("host=%s password=%s user=%s dbname=%s sslmode=require options=%s", dbHost, dbPassword, dbUser, dbName, dbOptions))
	if err != nil {
		log.Fatalln(err)
	}
	defer db.Close()

	err = migrate.Migrate(db)
	if err != nil {
		log.Fatalln(err)
	}

	file, err := os.OpenFile("waittimes.log", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666)
	if err != nil {
		log.Fatalf("Unable to open log file: %v", err)
	}
	defer file.Close()
	log.SetOutput(file)
	record(selected, fetch, insert)
}

// selectLocations returns the locations named on the command line, or every
// location when none is named.
func selectLocations(args []string) ([]string, error) {
	if len(args) == 0 {
		return locations, nil
	}
	for _, arg := range args {
		if !slices.Contains(locations, arg) {
			return nil, fmt.Errorf("unknown location %q, want one of %v", arg, locations)
		}
	}
	return args, nil
}

// record fetches each location's wait times and inserts them, logging any
// error and moving on to the next location.
func record(locations []string, fetch func(string) (*Response, error), insert func(*Response) error) {
	for _, loc := range locations {
		result, err := fetch(loc)
		if err != nil {
			log.Println(err)
			continue
		}

		if err := insert(result); err != nil {
			log.Println(err)
		}
	}
}

func insert(result *Response) error {
	_, err := db.NamedExec(`
			INSERT INTO waittime (
				location,
				patients_in_waiting_room_count,
				most_urgent_count,
				most_urgent_waittime,
				most_urgent_waittime_max,
				urgent_count,
				urgent_waittime,
				urgent_waittime_max,
				less_urgent_count,
				less_urgent_waittime,
				less_urgent_waittime_max,
				patients_being_treated_count,
				total_patients_count,
				patients_waiting_transfer_count,
				created_at
			) VALUES (
				:location,
				:patients_in_waiting_room_count,
				:most_urgent_count,
				:most_urgent_waittime,
				:most_urgent_waittime_max,
				:urgent_count,
				:urgent_waittime,
				:urgent_waittime_max,
				:less_urgent_count,
				:less_urgent_waittime,
				:less_urgent_waittime_max,
				:patients_being_treated_count,
				:total_patients_count,
				:patients_waiting_transfer_count,
				:created_at
			)`, result)
	return err
}

// fetch retrieves one location's wait times. It tries a plain HTTP request
// first and falls back to a real browser whenever the site answers with
// anything other than usable wait-time data, which is what happens when the
// bot manager decides this client is a robot.
func fetch(location string) (*Response, error) {
	reqBody := buildRequest(location)

	buf := new(bytes.Buffer)
	if err := json.NewEncoder(buf).Encode(reqBody); err != nil {
		return nil, err
	}

	result, err := fetchDirect(endpoint, buf)
	if err == nil {
		result.Location = location
		return result, nil
	}
	log.Printf("%s: %v; retrying through the browser helper", location, err)

	body, err := fetchViaBrowser(location)
	if err != nil {
		return nil, err
	}

	result, err = parseWorkflow(body)
	if err != nil {
		return nil, err
	}
	result.Location = location

	return result, nil
}

func fetchDirect(url string, data io.Reader) (*Response, error) {
	res, err := doPost(url, data)
	if err != nil {
		return nil, err
	}

	return parseResponse(res)
}

// fetchViaBrowserHelper runs the browser helper and returns the workflow JSON
// it retrieved.
func fetchViaBrowserHelper(location string) ([]byte, error) {
	cmd := helperCommand(location)

	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	stdout, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("browser helper failed: %w: %s", err, strings.TrimSpace(stderr.String()))
	}

	out := &helperOutput{}
	if err := json.Unmarshal(stdout, out); err != nil {
		return nil, fmt.Errorf("browser helper returned unparseable output: %w", err)
	}

	if !out.OK {
		reason := out.Error
		if reason == "" {
			reason = fmt.Sprintf("status %d", out.Status)
		}
		return nil, fmt.Errorf("browser helper could not retrieve wait times: %s", reason)
	}

	return out.Body, nil
}

// helperOutput is the envelope the browser helper prints on stdout.
type helperOutput struct {
	OK     bool            `json:"ok"`
	Status int             `json:"status"`
	Error  string          `json:"error"`
	Body   json.RawMessage `json:"body"`
}

type Request struct {
	AppName     string `json:"appName"`
	FeatureName string `json:"featureName"`
	MetaVars    Meta   `json:"metaVars"`
	QueryVars   Query  `json:"queryVars"`
	QueryName   string `json:"queryName"`
}

type Meta struct {
	ServiceID    *string `json:"service_id"`
	SaveLocation *string `json:"save_location"`
}

type Query struct {
	Service  string `json:"service"`
	Activity string `json:"activity"`
}

func buildRequest(location string) Request {
	location = fmt.Sprintf("ERWaitTimes_%s", location)
	return Request{
		AppName:     location,
		FeatureName: location,
		MetaVars:    Meta{nil, nil},
		QueryVars:   Query{location, location},
		QueryName:   location,
	}
}

func doPost(url string, data io.Reader) (*http.Response, error) {
	client := http.Client{
		Timeout: time.Second * 30,
		// A blocked client is answered with a redirect into the bot challenge.
		// Following it would only download the challenge page, so stop here and
		// let the caller hand the location to the browser helper instead.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	req, err := http.NewRequest(http.MethodPost, url, data)
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Language", "en-CA,en;q=0.9")
	req.Header.Set("User-Agent", userAgent)

	return client.Do(req)
}

type RawResponse struct {
	Data []TableElement `json:"data"`
}

type TableElement struct {
	Type     string         `json:"type"`
	Data     TableData      `json:"data"`
	Children []TableElement `json:"children"`
}

type TableData struct {
	Name  string `json:"name"`
	Value string `json:"value"`
	Text  string `json:"text"`
}

type Response struct {
	Location                string `db:"location"`
	PatientsInWaitingRoom   int    `db:"patients_in_waiting_room_count"`
	MostUrgentCount         int    `db:"most_urgent_count"`
	MostUrgentTime          string `db:"most_urgent_waittime"`
	MostUrgentTimeMax       int    `db:"most_urgent_waittime_max"`
	UrgentCount             int    `db:"urgent_count"`
	UrgentTime              string `db:"urgent_waittime"`
	UrgentTimeMax           int    `db:"urgent_waittime_max"`
	LessThanUrgentCount     int    `db:"less_urgent_count"`
	LessThanUrgentTime      string `db:"less_urgent_waittime"`
	LessThanUrgentTimeMax   int    `db:"less_urgent_waittime_max"`
	PatientsBeingTreated    int    `db:"patients_being_treated_count"`
	TotalPatients           int    `db:"total_patients_count"`
	PatientsWaitingTransfer int    `db:"patients_waiting_transfer_count"`
	Time                    string `db:"created_at"`
}

func parseResponse(res *http.Response) (*Response, error) {
	if res.Body != nil {
		defer res.Body.Close()
	}

	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("site answered with status %d", res.StatusCode)
	}

	body, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}

	return parseWorkflow(body)
}

// parseWorkflow turns the site's workflow JSON into a row. It reports an error
// rather than a zero value when the payload carries no wait-time table, so a
// challenge page can never be stored as a row of zeroes.
func parseWorkflow(body []byte) (*Response, error) {
	rawResponse := &RawResponse{}
	if err := json.Unmarshal(body, rawResponse); err != nil {
		return nil, err
	}

	loc, _ := time.LoadLocation("America/Halifax")
	response := &Response{}
	found := false
	for _, obj := range rawResponse.Data {
		if obj.Type == "TableV2" {
			if !tableShapeOK(obj) {
				return nil, errors.New("wait-time table is missing rows or cells")
			}
			found = true
			response.PatientsInWaitingRoom = unsafeStringtoInt(obj.Children[1].Children[1].Data.Text)
			response.MostUrgentCount = unsafeStringtoInt(obj.Children[2].Children[1].Data.Text)
			response.MostUrgentTime = obj.Children[2].Children[2].Data.Text
			response.MostUrgentTimeMax = stringToInt(obj.Children[2].Children[2].Data.Text)
			response.UrgentCount = unsafeStringtoInt(obj.Children[3].Children[1].Data.Text)
			response.UrgentTime = obj.Children[3].Children[2].Data.Text
			response.UrgentTimeMax = stringToInt(obj.Children[3].Children[2].Data.Text)
			response.LessThanUrgentCount = unsafeStringtoInt(obj.Children[4].Children[1].Data.Text)
			response.LessThanUrgentTime = obj.Children[4].Children[2].Data.Text
			response.LessThanUrgentTimeMax = stringToInt(obj.Children[4].Children[2].Data.Text)
			response.PatientsBeingTreated = unsafeStringtoInt(obj.Children[5].Children[1].Data.Text)
			response.TotalPatients = unsafeStringtoInt(obj.Children[7].Children[1].Data.Text)
			response.PatientsWaitingTransfer = unsafeStringtoInt(obj.Children[7].Children[1].Data.Text) - (unsafeStringtoInt(obj.Children[1].Children[1].Data.Text) + unsafeStringtoInt(obj.Children[5].Children[1].Data.Text))
			response.Time = time.Now().In(loc).Format("1/2/2006 15:04:05")
		}
	}

	if !found {
		return nil, errors.New("response carries no wait-time table")
	}

	return response, nil
}

// tableShapeOK reports whether the table carries every row and cell the parser
// reads. A partially rendered table is rejected here rather than panicking on a
// missing child.
func tableShapeOK(table TableElement) bool {
	const rows = 8
	if len(table.Children) < rows {
		return false
	}

	needed := []struct{ row, cells int }{
		{1, 2}, {2, 3}, {3, 3}, {4, 3}, {5, 2}, {7, 2},
	}
	for _, n := range needed {
		if len(table.Children[n.row].Children) < n.cells {
			return false
		}
	}

	return true
}

func stringToInt(str string) int {
	switch str {
	case "< 1 hour":
		return 1
	case "1-2 hours":
		return 2
	case "2-3 hours":
		return 3
	case "3-4 hours":
		return 4
	case "4-5 hours":
		return 5
	case "5-6 hours":
		return 6
	case "6-7 hours":
		return 7
	case "7-8 hours":
		return 8
	case "8-9 hours":
		return 9
	case "9-10 hours":
		return 10
	case "> 10 hours":
		return 11
	default:
		return 0
	}
}

func unsafeStringtoInt(str string) int {
	i, _ := strconv.Atoi(str)
	return i
}
