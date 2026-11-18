package workflow

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestServiceSnapshotAndJSON(t *testing.T) {
	services := []Service{{
		Image: "postgres:16", Aliases: []string{"postgres", "db"},
		Variables: map[string]string{"POSTGRES_USER": "service"},
	}}
	jobs := []Job{{ID: "test", Action: Command{Path: "sh"}, Services: services}}
	snapshot, err := New(jobs)
	if err != nil {
		t.Fatal(err)
	}
	services[0].Image = "changed"
	services[0].Aliases[0] = "changed"
	services[0].Variables["POSTGRES_USER"] = "changed"
	jobs[0].Services = nil

	first, ok := snapshot.Job("test")
	if !ok || first.Services[0].Image != "postgres:16" ||
		first.Services[0].Aliases[0] != "postgres" || first.Services[0].Variables["POSTGRES_USER"] != "service" {
		t.Fatalf("constructor retained caller-owned services: %#v", first.Services)
	}
	copy := CloneJob(first)
	copy.Services[0].Aliases[1] = "changed"
	copy.Services[0].Variables["POSTGRES_USER"] = "changed"
	first.Services[0].Image = "changed"
	first.Services[0].Aliases[0] = "changed"
	first.Services[0].Variables["POSTGRES_USER"] = "changed"
	fromList := snapshot.Jobs()
	fromList[0].Services[0].Aliases[1] = "changed"
	fromList[0].Services[0].Variables["POSTGRES_USER"] = "changed"

	again, _ := snapshot.Job("test")
	want := Service{Image: "postgres:16", Aliases: []string{"postgres", "db"}, Variables: map[string]string{"POSTGRES_USER": "service"}}
	if !reflect.DeepEqual(again.Services, []Service{want}) {
		t.Fatalf("returned services mutated snapshot: %#v", again.Services)
	}

	data, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Jobs []Job `json:"jobs"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Jobs) != 1 || !reflect.DeepEqual(decoded.Jobs[0].Services, []Service{want}) {
		t.Fatalf("JSON lost service data: %s", data)
	}
	empty, err := json.Marshal(Job{ID: "plain", Action: Command{Path: "sh"}, Services: []Service{{Image: "redis"}}})
	if err != nil || strings.Contains(string(empty), `"aliases"`) || strings.Contains(string(empty), `"variables"`) {
		t.Fatalf("empty optional service fields were not omitted: %s, %v", empty, err)
	}
	empty, err = json.Marshal(Job{ID: "plain", Action: Command{Path: "sh"}})
	if err != nil || strings.Contains(string(empty), `"services"`) {
		t.Fatalf("empty services were not omitted: %s, %v", empty, err)
	}
}

func TestNestedServiceSnapshotsAreImmutable(t *testing.T) {
	child, err := New([]Job{{
		ID: "child", Action: Command{Path: "sh"},
		Services: []Service{{Image: "redis", Aliases: []string{"redis"}, Variables: map[string]string{"MODE": "original"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	parent, err := New([]Job{{ID: "parent", Trigger: &Trigger{Workflow: &child}}})
	if err != nil {
		t.Fatal(err)
	}
	first, _ := parent.Job("parent")
	nested := first.Trigger.Workflow.Jobs()
	nested[0].Services[0].Aliases[0] = "changed"
	nested[0].Services[0].Variables["MODE"] = "changed"
	*first.Trigger.Workflow = Workflow{}

	second, _ := parent.Job("parent")
	service := second.Trigger.Workflow.Jobs()[0].Services[0]
	if service.Aliases[0] != "redis" || service.Variables["MODE"] != "original" {
		t.Fatalf("nested snapshot changed: %#v", service)
	}
	data, err := json.Marshal(second)
	if err != nil || !strings.Contains(string(data), `"services":[{"image":"redis"`) {
		t.Fatalf("nested JSON lost service: %s, %v", data, err)
	}
}

func TestServiceValidation(t *testing.T) {
	for name, service := range map[string]Service{
		"empty image":           {},
		"image whitespace":      {Image: "bad image"},
		"image control":         {Image: "bad\x00image"},
		"image other control":   {Image: "bad\x01image"},
		"empty alias":           {Image: "redis", Aliases: []string{""}},
		"invalid alias":         {Image: "redis", Aliases: []string{"invalid/host"}},
		"duplicate alias":       {Image: "redis", Aliases: []string{"Redis", "redis"}},
		"empty variable name":   {Image: "redis", Variables: map[string]string{"": "value"}},
		"invalid variable name": {Image: "redis", Variables: map[string]string{"A=B": "value"}},
		"nul variable value":    {Image: "redis", Variables: map[string]string{"KEY": "a\x00b"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := New([]Job{{ID: "job", Action: Command{Path: "sh"}, Services: []Service{service}}})
			if err == nil {
				t.Fatalf("accepted invalid service %#v", service)
			}
		})
	}
	_, err := New([]Job{{ID: "job", Action: Command{Path: "sh"}, Services: []Service{
		{Image: "one", Aliases: []string{"shared"}},
		{Image: "two", Aliases: []string{"SHARED"}},
	}}})
	if err == nil {
		t.Fatal("accepted duplicate aliases across services")
	}
}
