package triggers

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	// The production image is built FROM scratch and contains no zoneinfo files.
	_ "time/tzdata"

	"github.com/robfig/cron/v3"
	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"

	"github.com/giantswarm/muster/v5/internal/durable/expr"
	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

type definition struct {
	schedule                                        cron.Schedule
	min, max                                        time.Duration
	args, items, key, version, subject, cursor, gap *expr.Template
	fields                                          map[string]*expr.Template
	gapArgs                                         []*expr.Template
}

func compile(spec v1.TriggerSpec) (*definition, error) {
	env, err := expr.NewEnv(expr.Vars{"item", "result", "cursor", "gap"})
	if err != nil {
		return nil, err
	}
	d := &definition{min: time.Second, max: 10 * time.Minute, fields: map[string]*expr.Template{}}
	s := spec.Source
	var items, key, version, cursor, gap string
	args := s.Args
	switch {
	case s.Schedule != nil:
		zone, err := time.LoadLocation(s.Schedule.TimeZone)
		if err != nil || s.Schedule.TimeZone == "" || s.Schedule.TimeZone == "Local" {
			return nil, fmt.Errorf("invalid schedule time zone %q", s.Schedule.TimeZone)
		}
		// Parse the five cron fields separately from the location, so the cron cannot override timeZone.
		parser := cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)
		if strings.Contains(s.Schedule.Cron, "=") {
			return nil, errors.New("use timeZone to set the schedule location")
		}
		d.schedule, err = parser.Parse("CRON_TZ=" + zone.String() + " " + s.Schedule.Cron)
		if err != nil {
			return nil, err
		}
		key, version = "item.due", "item.due"
	case s.Events != nil:
		args = s.Events.Arguments
		items, key, version, cursor, gap = "result.events", "item.eventId", "item.eventId", "result.cursor", "result.truncated"
	case s.Tool != "":
		items, key, version, cursor, gap = s.Items, s.Key, s.Version, s.Cursor, s.Gap
	default:
		return nil, errors.New("trigger needs a source")
	}
	if spec.Interval.Min != "" {
		d.min, err = expr.ParseDuration(spec.Interval.Min)
		if err != nil {
			return nil, err
		}
	}
	if spec.Interval.Max != "" {
		d.max, err = expr.ParseDuration(spec.Interval.Max)
		if err != nil {
			return nil, err
		}
	}
	if d.max < d.min {
		return nil, errors.New("interval.max is shorter than interval.min")
	}
	path := func(s string) *expr.Template {
		if err != nil || s == "" {
			return nil
		}
		var t *expr.Template
		t, err = env.Template("${ " + s + " }")
		return t
	}
	d.items, d.key, d.version = path(items), path(key), path(version)
	d.cursor, d.gap, d.subject = path(cursor), path(gap), path(spec.Subject)
	for k, s := range spec.Fields {
		d.fields[k] = path(s)
		if err == nil && d.fields[k] == nil {
			return nil, fmt.Errorf("empty expression in fields.%s", k)
		}
	}
	if err != nil {
		return nil, err
	}
	if d.key == nil || d.version == nil || d.subject == nil || (d.schedule == nil && d.items == nil) {
		return nil, errors.New("source needs items, key, version and subject expressions")
	}
	d.args, err = arguments(env, args)
	if err != nil {
		return nil, err
	}
	for _, g := range spec.OnGap {
		t, err := arguments(env, g.Args)
		if err != nil {
			return nil, err
		}
		d.gapArgs = append(d.gapArgs, t)
	}
	return d, nil
}

func arguments(env *expr.Env, raw *extv1.JSON) (*expr.Template, error) {
	args := map[string]any{}
	if raw != nil {
		if err := json.Unmarshal(raw.Raw, &args); err != nil {
			return nil, fmt.Errorf("source arguments: %w", err)
		}
	}
	return env.Template(args)
}

type subject struct {
	key  string
	spec v1.ProcedureRunSpec
}

func valueString(t *expr.Template, vars map[string]any) (string, error) {
	v, err := t.Render(vars)
	if err != nil {
		return "", err
	}
	if s, ok := v.(string); ok && s != "" {
		return s, nil
	}
	return "", fmt.Errorf("expected a nonempty string, got %v", v)
}

func (d *definition) subjectFor(spec v1.TriggerSpec, item any) (subject, error) {
	vars := map[string]any{"item": item}
	id, err := valueString(d.key, vars)
	if err != nil {
		return subject{}, err
	}
	name, err := valueString(d.subject, vars)
	if err != nil {
		return subject{}, err
	}
	version, err := valueString(d.version, vars)
	if err != nil {
		return subject{}, err
	}
	run := v1.ProcedureRunSpec{Procedure: spec.Procedure, Queue: spec.Queue, Subject: name, Version: version}
	if len(d.fields) > 0 {
		fields := map[string]any{}
		for k, t := range d.fields {
			v, err := t.Render(vars)
			if err != nil {
				return subject{}, err
			}
			fields[k] = v
		}
		raw, err := json.Marshal(fields)
		if err != nil {
			return subject{}, err
		}
		run.Fields = &extv1.JSON{Raw: raw}
	}
	return subject{key: id, spec: run}, nil
}

type batch struct {
	subjects []subject
	cursor   string
	gap      bool
}

func (d *definition) decode(spec v1.TriggerSpec, result map[string]any) (batch, error) {
	vars := map[string]any{"result": result}
	var b batch
	value, err := d.items.Render(vars)
	if err != nil {
		return b, err
	}
	items, ok := value.([]any)
	if !ok {
		return b, fmt.Errorf("items must be a list, got %T", value)
	}
	for _, item := range items {
		s, err := d.subjectFor(spec, item)
		if err != nil {
			return b, err
		}
		b.subjects = append(b.subjects, s)
	}
	if d.cursor != nil {
		v, err := d.cursor.Render(vars)
		if err != nil {
			return b, err
		}
		if v != nil {
			b.cursor, ok = v.(string)
			if !ok {
				return b, errors.New("cursor must be a string or null")
			}
		}
	}
	if d.gap != nil {
		v, err := d.gap.Render(vars)
		if err != nil {
			return b, err
		}
		b.gap, ok = v.(bool)
		if !ok {
			return b, errors.New("gap must be a boolean")
		}
	}
	return b, nil
}
