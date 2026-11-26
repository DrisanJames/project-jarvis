package api

// WarmupAgentService — the portal's read-only window onto the Bedrock AgentCore
// warmup agent (agents/warmup in the mailing-saas repo; operator 2026-10-26:
// "TRULY AI… allow the agent to begin mailing", 2026-10-27: "build a dashboard
// I can review within the software").
//
// The agent's whole state lives in S3 (s3://jarvis-warmup-agent-<acct>/):
//
//	state/<inst>/rates.json           per domain x ISP group per-IP rate (the agent's control variable)
//	state/<inst>/plan.json            per date x domain x group CAP (the agent's budget)
//	state/<inst>/flags.json           pause flag
//	state/<inst>/supply_requests.json queued supply requests
//	state/<inst>/jit/<date>.json      every just-in-time top-up slot it injected today
//	journal/<inst>/<date>.jsonl       every run (tick/daily), action, lesson, top-up
//	sensors/<inst>/ticks/<date>.jsonl per-tick delivered/deferred/failed per domain x group (pmta_acct_raw)
//	knowledge/field_manual.md         the agent's own lessons
//	reports/<inst>/<date>.md          the agent's daily operator report
//
// This handler DISPLAYS; it computes nothing. It bundles the raw objects for
// one instance x Denver date and the React tab derives every number, so the
// portal and the agent read the same bytes. Session-authenticated path
// (/api/mailing/warmup-agent/*); S3 read via the ECS task role.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/go-chi/chi/v5"
)

type WarmupAgentService struct {
	s3           *s3.Client
	bucket       string // the warmup agent's own bucket
	agentsBucket string // jarvis-agents ECS state mirror (scheduling + data agents, change ledger)
	agentsPrefix string
	err          error
	modes        *AgentModeService // GET/PUT /agents/modes (agent_modes.go); nil = not mounted
}

var warmupInstRe = regexp.MustCompile(`^[a-z0-9]{2,16}$`)
var warmupDateRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

func NewWarmupAgentService() *WarmupAgentService {
	bucket := os.Getenv("WARMUP_AGENT_BUCKET")
	if bucket == "" {
		bucket = "jarvis-warmup-agent-146361001621"
	}
	region := os.Getenv("WARMUP_AGENT_REGION")
	if region == "" {
		region = "us-west-2"
	}
	agentsBucket, agentsPrefix := "ignite-pmta-engine", "jarvis-agents/state/agents/jobs/"
	if v := os.Getenv("JARVIS_STATE_S3"); strings.HasPrefix(v, "s3://") { // same env the ECS entrypoint uses
		if i := strings.Index(v[5:], "/"); i > 0 {
			agentsBucket, agentsPrefix = v[5:5+i], strings.TrimSuffix(v[5+i+1:], "/")+"/agents/jobs/"
		}
	}
	svc := &WarmupAgentService{bucket: bucket, agentsBucket: agentsBucket, agentsPrefix: agentsPrefix}
	cfg, err := awsconfig.LoadDefaultConfig(context.Background(), awsconfig.WithRegion(region))
	if err != nil {
		svc.err = err
		return svc
	}
	svc.s3 = s3.NewFromConfig(cfg)
	return svc
}

func (s *WarmupAgentService) RegisterRoutes(r chi.Router) {
	r.Route("/warmup-agent", func(wr chi.Router) {
		wr.Get("/overview", s.handleOverview)
	})
	r.Route("/agents", func(ar chi.Router) {
		ar.Get("/overview", s.handleAgentsOverview)
		if s.modes != nil { // lane agent modes (agent_modes.go) share the /agents prefix: chi allows one Route per prefix
			s.modes.routes(ar)
		}
	})
}

// WithModes mounts GET/PUT /agents/modes (the lane agent shadow|live flag, agent_modes.go) on this service's /agents route.
func (s *WarmupAgentService) WithModes(m *AgentModeService) *WarmupAgentService {
	s.modes = m
	return s
}

// agentsOverview — the scheduling agent (plan 21:00 MT + supervisor), the data
// agent (30-min passes) and the change ledger for one Denver date, raw.
//
//	scheduling_agent/<D-1>.json   the plan night that BUILT date D (journal keys: volume, rules, scorer, readiness, needs_you …)
//	scheduling_agent/<D>.json     tonight's plan (builds D+1), once it has run
//	scheduling_supervisor.json    per-date per-program attempts / outcome / paged
//	data_agent/<D>.json           {passes:[…], latest} — every 30-min pass with its 12 checks and repairs
//	data_agent/state.json         last_pass, last_verdicts, days[D] (attempts, paged, repairs), daily caches
//	ledger/change_ledger.jsonl    filtered to ids cl-<YYYYMMDD>-* (every LIVE change any agent or session made that day)
//	pmta_read/<D>.json            the PMTA A/B daily read (agents/reporting/pmta_daily_read.py, hourly): delivery per
//	                              server × ISP split Yahoo family / non-family, cells by slot today + tomorrow, SMTP
//	                              responses, flagged IPs, standing levels (operator 2026-10-27)
//	gmail_lane/<D>.json           the gmail lane's daily status (agents/jobs/gmail_lane_status.py): per property today
//	                              (sender, cap, delivered, opens, human clicks, complaints, 5.7.x blocks + first block),
//	                              cells today + 3 days, gmail_ramp levels/holds (operator 2026-10-27)
//	kumo_lane/<D>.json            the Kumo Colo1 day (agents/reporting/kumo_lane_today.py, every 30 min): board by slot ×
//	                              program × offer vs yesterday, delivery/engagement split Yahoo family / non-family, by ISP,
//	                              Apple HM08 by domain, KUMO-UNOPENED-5 cap, ramp keys, kumo decisions + gate age, Kumo ledger
//	ses_lane/<D>.json             the SES offer board today (agents/reporting/ses_lane_today.py, every 30 min): one row per
//	                              slot × offer split Yahoo family / non-family — delivered, delivery %, hard, complaints,
//	                              opens, clicks, conversions, payout + basis; cells not yet delivering; NOT TRACKED offers
type agentsOverview struct {
	Date       string `json:"date"`
	FetchedAt  string `json:"fetched_at"`
	Scheduling struct {
		PlanForDate json.RawMessage `json:"plan_for_date"`
		PlanTonight json.RawMessage `json:"plan_tonight"`
		Supervisor  json.RawMessage `json:"supervisor"`
	} `json:"scheduling"`
	Data struct {
		Journal json.RawMessage `json:"journal"`
		State   json.RawMessage `json:"state"`
	} `json:"data"`
	PMTA struct {
		Read json.RawMessage `json:"read"`
	} `json:"pmta"`
	Gmail struct {
		Lane json.RawMessage `json:"lane"`
	} `json:"gmail"`
	SES struct {
		Lane json.RawMessage `json:"lane"`
	} `json:"ses"`
	Kumo struct {
		Lane json.RawMessage `json:"lane"`
	} `json:"kumo"`
	// Jarvis Radar (agents/radar, 2026-11-13): latest.json = open external incidents with their lake impact verdict,
	// coverage, source candidates, model spend; <D>.json = that day's 06:00 briefing payload.
	Radar struct {
		Latest json.RawMessage `json:"latest"`
		Brief  json.RawMessage `json:"brief"`
	} `json:"radar"`
	Ledger []json.RawMessage `json:"ledger"`
	Errors map[string]string `json:"errors,omitempty"`
}

func (s *WarmupAgentService) handleAgentsOverview(w http.ResponseWriter, r *http.Request) {
	if s.err != nil || s.s3 == nil {
		writeJSONError(w, "agents S3 client unavailable: "+warmupErrString(s.err), http.StatusServiceUnavailable)
		return
	}
	date := r.URL.Query().Get("date")
	if date == "" {
		date = denverDate(time.Now())
	}
	if !warmupDateRe.MatchString(date) {
		writeJSONError(w, "date must be YYYY-MM-DD", http.StatusBadRequest)
		return
	}
	day, err := time.Parse("2006-01-02", date)
	if err != nil {
		writeJSONError(w, "date must be YYYY-MM-DD", http.StatusBadRequest)
		return
	}
	prev := day.AddDate(0, 0, -1).Format("2006-01-02")
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()

	out := agentsOverview{Date: date, FetchedAt: time.Now().UTC().Format(time.RFC3339), Errors: map[string]string{}}
	var mu sync.Mutex
	var wg sync.WaitGroup
	fail := func(k string, err error) { mu.Lock(); defer mu.Unlock(); out.Errors[k] = err.Error() }
	getJSON := func(k, key string, dst *json.RawMessage) {
		defer wg.Done()
		b, err := s.getFrom(ctx, s.agentsBucket, s.agentsPrefix+key)
		if err != nil {
			if !isS3NotFound(err) {
				fail(k, err)
			}
			return
		}
		if !json.Valid(b) {
			fail(k, errors.New("object is not valid JSON"))
			return
		}
		mu.Lock()
		*dst = json.RawMessage(b)
		mu.Unlock()
	}
	wg.Add(8)
	go getJSON("pmta.read", "state/pmta_read/"+date+".json", &out.PMTA.Read)
	go getJSON("gmail.lane", "state/gmail_lane/"+date+".json", &out.Gmail.Lane)
	go getJSON("scheduling.plan_for_date", "state/scheduling_agent/"+prev+".json", &out.Scheduling.PlanForDate)
	go getJSON("scheduling.plan_tonight", "state/scheduling_agent/"+date+".json", &out.Scheduling.PlanTonight)
	go getJSON("scheduling.supervisor", "state/scheduling_supervisor.json", &out.Scheduling.Supervisor)
	go getJSON("data.journal", "state/data_agent/"+date+".json", &out.Data.Journal)
	go getJSON("data.state", "state/data_agent/state.json", &out.Data.State)
	wg.Add(1) // ses_lane/<D>.json — the SES offer board today, slot × offer, Yahoo family / non-family (agents/reporting/ses_lane_today.py)
	go getJSON("ses.lane", "state/ses_lane/"+date+".json", &out.SES.Lane)
	wg.Add(1) // kumo_lane/<D>.json — the Kumo Colo1 day as reported to the operator daily (agents/reporting/kumo_lane_today.py)
	go getJSON("kumo.lane", "state/kumo_lane/"+date+".json", &out.Kumo.Lane)
	wg.Add(2) // radar/latest.json + radar/<D>.json — Jarvis Radar (agents/radar/report.py write_latest / briefing)
	go getJSON("radar.latest", "state/radar/latest.json", &out.Radar.Latest)
	go getJSON("radar.brief", "state/radar/"+date+".json", &out.Radar.Brief)
	go func() {
		defer wg.Done()
		rows, err := s.ledgerForDate(ctx, strings.ReplaceAll(date, "-", ""))
		if err != nil {
			fail("ledger", err)
			return
		}
		mu.Lock()
		out.Ledger = rows
		mu.Unlock()
	}()
	wg.Wait()
	if out.Ledger == nil {
		out.Ledger = []json.RawMessage{}
	}
	if len(out.Errors) == 0 {
		out.Errors = nil
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

// ledgerForDate streams the change ledger (≈10 MB, append-only JSONL) and keeps
// the day's rows by id prefix "cl-YYYYMMDD" — a filter, not a computation.
// ledgerLineOnDenverDay: the line's id has one of the prefixes and its ts falls on the Denver calendar day.
func ledgerLineOnDenverDay(line []byte, prefixes []string, day time.Time, loc *time.Location) bool {
	head := string(line[:min(len(line), 48)])
	hit := false
	for _, p := range prefixes {
		if strings.Contains(head, p) {
			hit = true
			break
		}
	}
	if !hit {
		return false
	}
	var r struct {
		TS string `json:"ts"`
	}
	if json.Unmarshal(line, &r) != nil {
		return false
	}
	t, err := time.Parse(time.RFC3339, r.TS)
	if err != nil {
		return false
	}
	y, m, d := t.In(loc).Date()
	return y == day.Year() && m == day.Month() && d == day.Day()
}

func (s *WarmupAgentService) ledgerForDate(ctx context.Context, yyyymmdd string) ([]json.RawMessage, error) {
	key := s.agentsPrefix + "ledger/change_ledger.jsonl"
	res, err := s.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.agentsBucket, Key: &key})
	if err != nil {
		if isS3NotFound(err) {
			return []json.RawMessage{}, nil
		}
		return nil, err
	}
	defer res.Body.Close()
	// Ids carry the UTC date, so a change after 18:00 MT is cl-<D+1>: scan D and D+1, keep rows whose ts is on the Denver day.
	day, err := time.Parse("20060102", yyyymmdd)
	if err != nil {
		return nil, err
	}
	loc, err := time.LoadLocation("America/Denver")
	if err != nil {
		return nil, err
	}
	prefixes := []string{}
	for _, d := range []string{yyyymmdd, day.AddDate(0, 0, 1).Format("20060102")} {
		prefixes = append(prefixes, `"id": "cl-`+d, `"id":"cl-`+d)
	}
	rows := []json.RawMessage{}
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(make([]byte, 0, 1<<20), 16<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if !ledgerLineOnDenverDay(line, prefixes, day, loc) {
			continue
		}
		rows = append(rows, json.RawMessage(append([]byte(nil), line...)))
	}
	return rows, sc.Err()
}

// warmupOverview is the raw bundle. Every field is the S3 object as-is (JSON
// passthrough, JSONL as an array of objects, markdown as text); a missing
// object is null — "no rows", never a zero.
type warmupOverview struct {
	Instance       string            `json:"instance"`
	Date           string            `json:"date"`
	Bucket         string            `json:"bucket"`
	FetchedAt      string            `json:"fetched_at"`
	Rates          json.RawMessage   `json:"rates"`
	Plan           json.RawMessage   `json:"plan"`
	Flags          json.RawMessage   `json:"flags"`
	SupplyRequests json.RawMessage   `json:"supply_requests"`
	Jit            json.RawMessage   `json:"jit"`
	BoxLast        json.RawMessage   `json:"box_last"`
	Journal        []json.RawMessage `json:"journal"`
	Ticks          []json.RawMessage `json:"ticks"`
	FieldManual    *string           `json:"field_manual"`
	Report         *string           `json:"report"`
	Errors         map[string]string `json:"errors,omitempty"`
}

func (s *WarmupAgentService) handleOverview(w http.ResponseWriter, r *http.Request) {
	if s.err != nil || s.s3 == nil {
		writeJSONError(w, "warmup agent S3 client unavailable: "+warmupErrString(s.err), http.StatusServiceUnavailable)
		return
	}
	inst := r.URL.Query().Get("instance")
	if inst == "" {
		inst = "colo2"
	}
	date := r.URL.Query().Get("date")
	if date == "" {
		date = denverDate(time.Now())
	}
	if !warmupInstRe.MatchString(inst) || !warmupDateRe.MatchString(date) {
		writeJSONError(w, "instance must be [a-z0-9]{2,16}; date must be YYYY-MM-DD", http.StatusBadRequest)
		return
	}
	// light=1 (the Agents tab's 7-day strip): rates/plan/jit/journal/ticks only — journal rows without their `final`
	// note text, no field manual, report or box snapshot. ~1/8 the bytes of the full bundle; same objects, nothing computed.
	light := r.URL.Query().Get("light") == "1"
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	out := warmupOverview{Instance: inst, Date: date, Bucket: s.bucket, FetchedAt: time.Now().UTC().Format(time.RFC3339), Errors: map[string]string{}}
	var mu sync.Mutex
	var wg sync.WaitGroup
	fail := func(k string, err error) {
		mu.Lock()
		defer mu.Unlock()
		out.Errors[k] = err.Error()
	}
	getJSON := func(k, key string, dst *json.RawMessage) {
		defer wg.Done()
		b, err := s.get(ctx, key)
		if err != nil {
			if !isS3NotFound(err) {
				fail(k, err)
			}
			return
		}
		if !json.Valid(b) {
			fail(k, errors.New("object is not valid JSON"))
			return
		}
		mu.Lock()
		*dst = json.RawMessage(b)
		mu.Unlock()
	}
	getLines := func(k, key string, dst *[]json.RawMessage) {
		defer wg.Done()
		b, err := s.get(ctx, key)
		if err != nil {
			if !isS3NotFound(err) {
				fail(k, err)
			}
			return
		}
		rows := make([]json.RawMessage, 0, 256)
		sc := bufio.NewScanner(strings.NewReader(string(b)))
		sc.Buffer(make([]byte, 0, 1<<20), 8<<20) // a tick's final text can run to ~4k; be generous
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" || !json.Valid([]byte(line)) {
				continue
			}
			if light && k == "journal" {
				var m map[string]json.RawMessage
				if json.Unmarshal([]byte(line), &m) == nil {
					if string(m["kind"]) == `"note"` { // the note row duplicates the run's final text
						continue
					}
					delete(m, "final")
					delete(m, "domains") // per-slot top-up detail (per domain wanted/held/per_isp); `added` stays
					if b, err := json.Marshal(m); err == nil {
						line = string(b)
					}
				}
			}
			rows = append(rows, json.RawMessage(line))
		}
		mu.Lock()
		*dst = rows
		mu.Unlock()
	}
	getText := func(k, key string, dst **string) {
		defer wg.Done()
		b, err := s.get(ctx, key)
		if err != nil {
			if !isS3NotFound(err) {
				fail(k, err)
			}
			return
		}
		t := string(b)
		mu.Lock()
		*dst = &t
		mu.Unlock()
	}

	wg.Add(7)
	go getJSON("rates", "state/"+inst+"/rates.json", &out.Rates)
	go getJSON("plan", "state/"+inst+"/plan.json", &out.Plan)
	go getJSON("flags", "state/"+inst+"/flags.json", &out.Flags)
	go getJSON("supply_requests", "state/"+inst+"/supply_requests.json", &out.SupplyRequests)
	go getJSON("jit", "state/"+inst+"/jit/"+date+".json", &out.Jit)
	go getLines("journal", "journal/"+inst+"/"+date+".jsonl", &out.Journal)
	go getLines("ticks", "sensors/"+inst+"/ticks/"+date+".jsonl", &out.Ticks)
	if !light {
		wg.Add(3)
		go getJSON("box_last", "sensors/"+inst+"/box_last.json", &out.BoxLast)
		go getText("field_manual", "knowledge/field_manual.md", &out.FieldManual)
		go getText("report", "reports/"+inst+"/"+date+".md", &out.Report)
	}
	wg.Wait()

	if len(out.Errors) == 0 {
		out.Errors = nil
	}
	if out.Journal == nil {
		out.Journal = []json.RawMessage{}
	}
	if out.Ticks == nil {
		out.Ticks = []json.RawMessage{}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

func (s *WarmupAgentService) get(ctx context.Context, key string) ([]byte, error) {
	return s.getFrom(ctx, s.bucket, key)
}

func (s *WarmupAgentService) getFrom(ctx context.Context, bucket, key string) ([]byte, error) {
	res, err := s.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: &bucket, Key: &key})
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	return io.ReadAll(io.LimitReader(res.Body, 16<<20))
}

func isS3NotFound(err error) bool {
	var nsk *types.NoSuchKey
	if errors.As(err, &nsk) {
		return true
	}
	return strings.Contains(err.Error(), "NoSuchKey") || strings.Contains(err.Error(), "NotFound")
}

func warmupErrString(err error) string {
	if err == nil {
		return "not initialised"
	}
	return err.Error()
}

// denverDate — the agent's days are Denver days (agents/warmup/state.denver_date).
func denverDate(t time.Time) string {
	loc, err := time.LoadLocation("America/Denver")
	if err != nil {
		return t.UTC().Format("2006-01-02")
	}
	return t.In(loc).Format("2006-01-02")
}
