package pipeline

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const notifyDefinition = `{
  "pipeline_id": "pl-notify",
  "pipeline_name": "notify",
  "s3_bucket": "bkt",
  "stages": [{"stage_id": "only", "instance_type": "t3.micro", "instance_count": 1, "command": "true"}],
  "notification_email": "ops@example.com"
}`

// #1733, the definition: notification_email is read from the file launch
// loads, and kept in the definition launch uploads for the orchestrator.
func TestDefinitionCarriesTheNotificationEmail(t *testing.T) {
	file := filepath.Join(t.TempDir(), "pipeline.json")
	if err := os.WriteFile(file, []byte(notifyDefinition), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := LoadPipelineFromFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	if p.NotificationEmail != "ops@example.com" {
		t.Fatalf("NotificationEmail = %q after loading a definition that sets notification_email", p.NotificationEmail)
	}

	// What `spawn pipeline launch` uploads (json.MarshalIndent of p) and the
	// orchestrator downloads.
	up, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	back, err := LoadPipelineFromJSON(up)
	if err != nil {
		t.Fatal(err)
	}
	if back.NotificationEmail != "ops@example.com" {
		t.Errorf("the uploaded definition lost notification_email:\n%s", up)
	}
}

// #1733: the run's record carries the definition's notification_email, which
// is where the orchestrator reads it. Launch built the record field by field
// and left it out, so no pipeline ever sent a notification.
func TestNewRunStateCarriesTheNotificationEmail(t *testing.T) {
	p, err := LoadPipelineFromJSON([]byte(notifyDefinition))
	if err != nil {
		t.Fatal(err)
	}
	st := NewRunState(p, RunInfo{RunID: "r1", CreatedAt: time.Now()})
	if st.NotificationEmail != "ops@example.com" {
		t.Errorf("record NotificationEmail = %q, want the definition's ops@example.com", st.NotificationEmail)
	}

	p.NotificationEmail = ""
	if st := NewRunState(p, RunInfo{RunID: "r2"}); st.NotificationEmail != "" {
		t.Errorf("record NotificationEmail = %q for a definition without one", st.NotificationEmail)
	}
}

// The class #1733 belongs to: a definition setting with a namesake in the
// record (same JSON name, same type) that launch does not copy, so the
// orchestrator, which reads the record, never sees it. Every such field is
// found by reflection, set, and must arrive.
func TestNewRunStateCopiesEveryNamesakeSetting(t *testing.T) {
	stateFields := map[string]reflect.StructField{}
	st := reflect.TypeOf(PipelineState{})
	for i := 0; i < st.NumField(); i++ {
		if name := jsonName(st.Field(i)); name != "" {
			stateFields[name] = st.Field(i)
		}
	}

	var p Pipeline
	pv := reflect.ValueOf(&p).Elem()
	var shared []string
	for i := 0; i < pv.NumField(); i++ {
		f := pv.Type().Field(i)
		name := jsonName(f)
		sf, ok := stateFields[name]
		if !ok || sf.Type != f.Type {
			continue // not a namesake (stages are []Stage in one, []StageState in the other)
		}
		shared = append(shared, name)
		setDistinct(t, pv.Field(i), name)
	}
	if len(shared) == 0 {
		t.Fatal("found no definition field with a namesake in PipelineState: the discovery is broken")
	}
	if !strings.Contains(strings.Join(shared, " "), "notification_email") {
		t.Fatalf("notification_email is not among the namesake fields %v", shared)
	}

	got := reflect.ValueOf(NewRunState(&p, RunInfo{})).Elem()
	for _, name := range shared {
		// The names come from the two struct types' own fields, not from input.
		want := pv.FieldByName(fieldByJSON(t, pv.Type(), name)) // nosemgrep: go.lang.security.audit.unsafe-reflect-by-name.unsafe-reflect-by-name
		have := got.FieldByName(stateFields[name].Name)         // nosemgrep: go.lang.security.audit.unsafe-reflect-by-name.unsafe-reflect-by-name
		if !reflect.DeepEqual(want.Interface(), have.Interface()) {
			t.Errorf("%s: the record has %v, the definition %v: launch does not copy it, so the orchestrator never sees it",
				name, describe(have), describe(want))
		}
	}
}

func jsonName(f reflect.StructField) string {
	name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
	if name == "-" {
		return ""
	}
	return name
}

func fieldByJSON(t *testing.T, typ reflect.Type, name string) string {
	t.Helper()
	for i := 0; i < typ.NumField(); i++ {
		if jsonName(typ.Field(i)) == name {
			return typ.Field(i).Name
		}
	}
	t.Fatalf("no field with JSON name %s", name)
	return ""
}

// setDistinct gives v a non-zero value of its own. A kind it does not handle
// fails the test, rather than leaving a new field unchecked.
func setDistinct(t *testing.T, v reflect.Value, name string) {
	t.Helper()
	switch {
	case v.Kind() == reflect.String:
		v.SetString("set-" + name)
	case v.Kind() == reflect.Bool:
		v.SetBool(true)
	case v.Kind() == reflect.Int || v.Kind() == reflect.Int64:
		v.SetInt(7)
	case v.Kind() == reflect.Float64:
		v.SetFloat(7.5)
	case v.Kind() == reflect.Pointer && v.Type().Elem().Kind() == reflect.Float64:
		f := 7.5
		v.Set(reflect.ValueOf(&f))
	default:
		t.Fatalf("%s: setDistinct has no value for %s; add one", name, v.Type())
	}
}

func describe(v reflect.Value) any {
	if v.Kind() == reflect.Pointer && !v.IsNil() {
		return v.Elem().Interface()
	}
	return v.Interface()
}

// A notification_email SNS cannot subscribe is refused at validate, rather
// than only warned about in the orchestrator's log while the run notifies no
// one.
func TestValidateNotificationEmail(t *testing.T) {
	for _, email := range []string{"", "ops@example.com", "first.last+pipelines@sub.example.org"} {
		p, _ := LoadPipelineFromJSON([]byte(notifyDefinition))
		p.NotificationEmail = email
		if err := p.Validate(); err != nil {
			t.Errorf("notification_email %q refused: %v", email, err)
		}
	}
	for _, email := range []string{"ops", "ops@", "Ops <ops@example.com>", " ops@example.com", "a@example.com, b@example.com"} {
		p, _ := LoadPipelineFromJSON([]byte(notifyDefinition))
		p.NotificationEmail = email
		err := p.Validate()
		if err == nil || !strings.Contains(err.Error(), "notification_email") {
			t.Errorf("notification_email %q: err = %v, want it refused", email, err)
		}
	}
}
