package main

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/fughilli/hitl-reserve/api"
	"github.com/fughilli/hitl-reserve/engine"
)

func scrape(t *testing.T, url string) string {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s = %d", url, resp.StatusCode)
	}
	return string(b)
}

func TestScheduleMetrics(t *testing.T) {
	for _, mode := range []string{engine.PlannerOff, engine.PlannerShadow} {
		t.Run(mode, func(t *testing.T) {
			srv, _ := planServer(t, mode)
			_, a, _ := postReserve(t, srv.URL, api.ReserveRequest{Owner: "a", SSHPublicKey: "k"})
			_, _, _ = postReserve(t, srv.URL, api.ReserveRequest{Owner: "mesh", SSHPublicKey: "k", Shape: &api.Shape{
				Members: []api.ShapeMember{{UnitType: "esp32c6", Count: 2}}, Colocation: &api.Colocation{Within: "rf"}}})
			body := scrape(t, srv.URL+"/metrics/schedule")
			for _, want := range []string{
				"# TYPE hitl_schedule_event gauge",
				`hitl_schedule_generated_seconds{host="rig"} `,
				`hitl_schedule_planner{host="rig",mode="` + mode + `"} 1`,
				`hitl_schedule_event{host="rig",kind="running",seq="0",state="1x[any] a #` + a.ID + `",unit="c6-a"} `,
				`hitl_schedule_event{host="rig",kind="free",seq="0",state="free",unit="c6-b"} `,
			} {
				if mode != engine.PlannerOff && strings.Contains(want, `unit="c6-b"`) {
					continue // the planned gang occupies c6-b later; its first event is still free
				}
				if !strings.Contains(body, want) {
					t.Fatalf("missing %q in:\n%s", want, body)
				}
			}
			planned := strings.Contains(body, `kind="planned"`)
			if planned != (mode != engine.PlannerOff) {
				t.Fatalf("planned slots exported=%v with planner %s:\n%s", planned, mode, body)
			}
		})
	}
}
