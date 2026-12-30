package processor

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/free5gc/nssf/pkg/factory"
	"github.com/free5gc/openapi/models"
)

// require is a minimal stand-in so the module does not take a new test dependency.
type requireLite struct{}

var require requireLite

func msg(args []any) string {
	if len(args) == 0 {
		return ""
	}
	return fmt.Sprint(args...)
}

func (requireLite) Equal(t *testing.T, want, got any, args ...any) {
	t.Helper()
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("want %#v, got %#v %s", want, got, msg(args))
	}
}

func (requireLite) Len(t *testing.T, v any, n int, args ...any) {
	t.Helper()
	if l := reflect.ValueOf(v).Len(); l != n {
		t.Fatalf("want length %d, got %d %s", n, l, msg(args))
	}
}

func (requireLite) Empty(t *testing.T, v any) {
	t.Helper()
	if reflect.ValueOf(v).Len() != 0 {
		t.Fatalf("want empty, got %#v", v)
	}
}

func (requireLite) LessOrEqual(t *testing.T, a, b int) {
	t.Helper()
	if a > b {
		t.Fatalf("want %d <= %d", a, b)
	}
}

func (requireLite) ElementsMatch(t *testing.T, want, got []string, args ...any) {
	t.Helper()
	w, g := append([]string(nil), want...), append([]string(nil), got...)
	sort.Strings(w)
	sort.Strings(g)
	if !reflect.DeepEqual(w, g) {
		t.Fatalf("want %v, got %v %s", w, g, msg(args))
	}
}

func notifyTestTai(tac string) models.Tai {
	return models.Tai{PlmnId: &models.PlmnId{Mcc: "208", Mnc: "93"}, Tac: tac}
}

func notifyTestSupported(tac string, sst ...int32) models.Nssf_NSSAIAvail_SupportedNssaiAvailabilityData {
	tai := notifyTestTai(tac)
	data := models.Nssf_NSSAIAvail_SupportedNssaiAvailabilityData{Tai: &tai}
	for _, s := range sst {
		data.SupportedSnssaiList = append(data.SupportedSnssaiList, models.ExtSnssai{Sst: s})
	}
	return data
}

func TestChangedAvailability(t *testing.T) {
	type S = models.Nssf_NSSAIAvail_SupportedNssaiAvailabilityData
	for _, tc := range []struct {
		name          string
		prev, cur     []S
		wantTacs      []string
		wantEmptyTacs []string
	}{
		{"unchanged", []S{notifyTestSupported("000001", 1)}, []S{notifyTestSupported("000001", 1)}, nil, nil},
		{
			"list changed",
			[]S{notifyTestSupported("000001", 1)},
			[]S{notifyTestSupported("000001", 1, 2)},
			[]string{"000001"},
			nil,
		},
		{"new TAI", nil, []S{notifyTestSupported("000002", 1)}, []string{"000002"}, nil},
		{
			"TAI removed",
			[]S{notifyTestSupported("000003", 1)},
			nil,
			[]string{"000003"},
			[]string{"000003"},
		},
		{
			"only the changed TAI",
			[]S{notifyTestSupported("000001", 1), notifyTestSupported("000002", 1)},
			[]S{notifyTestSupported("000001", 1), notifyTestSupported("000002", 1, 2)},
			[]string{"000002"},
			nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupNotifyConfig(t)
			got := changedAvailability(tc.prev, tc.cur)
			var tacs, empty []string
			for _, g := range got {
				tacs = append(tacs, g.Tai.Tac)
				if len(g.SupportedSnssaiList) == 0 {
					empty = append(empty, g.Tai.Tac)
				}
			}
			require.Equal(t, tc.wantTacs, tacs)
			require.Equal(t, tc.wantEmptyTacs, empty)
		})
	}
}

func setupNotifyConfig(t *testing.T) {
	t.Helper()
	old := factory.NssfConfig
	factory.NssfConfig = &factory.Config{Configuration: &factory.Configuration{}}
	for _, tac := range []string{"000001", "000002", "000003"} {
		tai := notifyTestTai(tac)
		factory.NssfConfig.Configuration.TaList = append(factory.NssfConfig.Configuration.TaList,
			factory.TaConfig{Tai: &tai})
	}
	t.Cleanup(func() { factory.NssfConfig = old })
}

type notifyReceiver struct {
	mu   sync.Mutex
	got  []models.Nssf_NSSAIAvail_NssfEventNotification
	hits chan struct{}
}

func newNotifyReceiver(t *testing.T) (*notifyReceiver, string) {
	t.Helper()
	r := &notifyReceiver{hits: make(chan struct{}, 16)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			t.Error(err)
		}
		var n models.Nssf_NSSAIAvail_NssfEventNotification
		if err := json.Unmarshal(body, &n); err != nil {
			t.Error(err)
		}
		r.mu.Lock()
		r.got = append(r.got, n)
		r.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		r.hits <- struct{}{}
	}))
	t.Cleanup(srv.Close)
	return r, srv.URL
}

func (r *notifyReceiver) wait(t *testing.T) {
	t.Helper()
	select {
	case <-r.hits:
	case <-time.After(5 * time.Second):
		t.Fatal("no notification received")
	}
}

func (r *notifyReceiver) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.got)
}

func TestPutNotifiesOtherSubscribersOnly(t *testing.T) {
	gin.SetMode(gin.TestMode)
	setupNotifyConfig(t)
	factory.NssfConfig.Configuration.SupportedNssaiInPlmnList = []factory.SupportedNssaiInPlmn{{
		PlmnId:              &models.PlmnId{Mcc: "208", Mnc: "93"},
		SupportedSnssaiList: []models.Snssai{{Sst: 1}},
	}}
	other, otherURL := newNotifyReceiver(t)
	owner, ownerURL := newNotifyReceiver(t)
	disjoint, disjointURL := newNotifyReceiver(t)
	expired, expiredURL := newNotifyReceiver(t)

	tai := notifyTestTai("000001")
	past := time.Now().Add(-time.Minute)
	future := time.Now().Add(time.Hour)
	mk := func(id, owner, uri string, tais []models.Tai, expiry *time.Time) factory.Subscription {
		return factory.Subscription{
			SubscriptionId: id, OwnerNfId: owner,
			SubscriptionData: &models.Nssf_NSSAIAvail_NssfEventSubscriptionCreateData{
				NfNssaiAvailabilityUri: uri, TaiList: tais, Expiry: expiry,
			},
		}
	}
	factory.NssfConfig.Subscriptions = []factory.Subscription{
		mk("1", "amf-b", otherURL, []models.Tai{tai}, &future),
		mk("2", "amf-a", ownerURL, []models.Tai{tai}, nil),
		mk("3", "amf-c", disjointURL, []models.Tai{notifyTestTai("0000ff")}, nil),
		mk("4", "amf-d", expiredURL, []models.Tai{tai}, &past),
	}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	(&Processor{}).NssaiAvailabilityNfInstanceUpdate(c, models.Nssf_NSSAIAvail_NssaiAvailabilityInfo{
		SupportedNssaiAvailabilityData: []models.Nssf_NSSAIAvail_SupportedNssaiAvailabilityData{
			notifyTestSupported("000001", 1),
		},
	}, "amf-a")
	require.Equal(t, http.StatusOK, w.Code)

	other.wait(t)
	time.Sleep(200 * time.Millisecond)
	require.Equal(t, 1, other.count())
	require.Equal(t, 0, owner.count(), "the NF that made the change is not notified")
	require.Equal(t, 0, disjoint.count(), "a subscription for another TAI is not notified")
	require.Equal(t, 0, expired.count(), "an expired subscription is not notified")

	n := other.got[0]
	require.Equal(t, "1", n.SubscriptionId)
	require.Len(t, n.AuthorizedNssaiAvailabilityData, 1)
	require.Equal(t, "000001", n.AuthorizedNssaiAvailabilityData[0].Tai.Tac)
	require.Equal(t, int32(1), n.AuthorizedNssaiAvailabilityData[0].SupportedSnssaiList[0].Sst)

	ids := []string{}
	for _, s := range factory.NssfConfig.Subscriptions {
		ids = append(ids, s.SubscriptionId)
	}
	require.ElementsMatch(t, []string{"1", "2", "3"}, ids, "the expired subscription is removed")

	// An identical second PUT changes nothing, so nothing more is sent.
	w = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(w)
	(&Processor{}).NssaiAvailabilityNfInstanceUpdate(c, models.Nssf_NSSAIAvail_NssaiAvailabilityInfo{
		SupportedNssaiAvailabilityData: []models.Nssf_NSSAIAvail_SupportedNssaiAvailabilityData{
			notifyTestSupported("000001", 1),
		},
	}, "amf-a")
	time.Sleep(200 * time.Millisecond)
	require.Equal(t, 1, other.count())
}

func TestDeleteNotifiesWithEmptyList(t *testing.T) {
	gin.SetMode(gin.TestMode)
	setupNotifyConfig(t)
	other, otherURL := newNotifyReceiver(t)
	tai := notifyTestTai("000001")
	factory.NssfConfig.Configuration.AmfList = []factory.AmfConfig{{
		NfId: "amf-a",
		SupportedNssaiAvailabilityData: []models.Nssf_NSSAIAvail_SupportedNssaiAvailabilityData{
			notifyTestSupported("000001", 1),
		},
	}}
	factory.NssfConfig.Subscriptions = []factory.Subscription{{
		SubscriptionId: "1", OwnerNfId: "amf-b",
		SubscriptionData: &models.Nssf_NSSAIAvail_NssfEventSubscriptionCreateData{
			NfNssaiAvailabilityUri: otherURL, TaiList: []models.Tai{tai},
		},
	}}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	(&Processor{}).NssaiAvailabilityNfInstanceDelete(c, "amf-a")
	c.Writer.WriteHeaderNow()
	require.Equal(t, http.StatusNoContent, w.Code)

	other.wait(t)
	require.Equal(t, 1, other.count())
	require.Empty(t, other.got[0].AuthorizedNssaiAvailabilityData[0].SupportedSnssaiList)
}

func TestNotificationDeliveryIsBounded(t *testing.T) {
	setupNotifyConfig(t)
	block := make(chan struct{})
	started := make(chan struct{}, maxNotifyInFlight+8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-block
	}))
	defer srv.Close()
	defer close(block)

	tai := notifyTestTai("000001")
	for i := 0; i < maxNotifyInFlight+8; i++ {
		factory.NssfConfig.Subscriptions = append(factory.NssfConfig.Subscriptions, factory.Subscription{
			SubscriptionId: "s", OwnerNfId: "x",
			SubscriptionData: &models.Nssf_NSSAIAvail_NssfEventSubscriptionCreateData{
				NfNssaiAvailabilityUri: srv.URL, TaiList: []models.Tai{tai},
			},
		})
	}

	done := make(chan struct{})
	go func() {
		(&Processor{}).notifyAvailabilityChange("amf-a", nil,
			[]models.Nssf_NSSAIAvail_SupportedNssaiAvailabilityData{notifyTestSupported("000001", 1)})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("notifyAvailabilityChange blocked on slow subscribers")
	}
	time.Sleep(300 * time.Millisecond)
	require.LessOrEqual(t, len(started), maxNotifyInFlight)
}

func TestUnconfiguredTaiDoesNotNotify(t *testing.T) {
	setupNotifyConfig(t)
	other, otherURL := newNotifyReceiver(t)
	tai := notifyTestTai("0000aa") // not in TaList
	factory.NssfConfig.Subscriptions = []factory.Subscription{{
		SubscriptionId: "1", OwnerNfId: "amf-b",
		SubscriptionData: &models.Nssf_NSSAIAvail_NssfEventSubscriptionCreateData{
			NfNssaiAvailabilityUri: otherURL, TaiList: []models.Tai{tai},
		},
	}}
	(&Processor{}).notifyAvailabilityChange("amf-a", nil,
		[]models.Nssf_NSSAIAvail_SupportedNssaiAvailabilityData{notifyTestSupported("0000aa", 1)})
	time.Sleep(300 * time.Millisecond)
	require.Equal(t, 0, other.count())
}

func TestRejectUnsafeAddress(t *testing.T) {
	for addr, wantErr := range map[string]bool{
		"127.0.0.1:80":       false,
		"10.1.2.3:80":        false,
		"[::1]:80":           false,
		"169.254.169.254:80": true,
		"[fe80::1]:80":       true,
		"0.0.0.0:80":         true,
		"100.100.100.200:80": true,
		"224.0.0.1:80":       true,
		"not-an-address":     true,
	} {
		err := rejectUnsafeAddress("tcp", addr, nil)
		if (err != nil) != wantErr {
			t.Errorf("%s: wantErr=%v, got %v", addr, wantErr, err)
		}
	}
}

func TestPerHostDeliveryCap(t *testing.T) {
	for i := 0; i < maxNotifyPerHost; i++ {
		if !reserveHost("h:1") {
			t.Fatal("reservation below the cap must succeed")
		}
	}
	if reserveHost("h:1") {
		t.Fatal("a delivery beyond the per-host cap must be refused")
	}
	if !reserveHost("other:1") {
		t.Fatal("another host must not be affected")
	}
	releaseHost("other:1")
	for i := 0; i < maxNotifyPerHost; i++ {
		releaseHost("h:1")
	}
}

func TestSubscriptionCreateRejectsBadCallbackURI(t *testing.T) {
	gin.SetMode(gin.TestMode)
	setupNotifyConfig(t)
	for _, uri := range []string{"", "ftp://amf.example/cb", "http:///cb", "/relative"} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		(&Processor{}).NssaiAvailabilitySubscriptionCreate(c, models.Nssf_NSSAIAvail_NssfEventSubscriptionCreateData{
			NfNssaiAvailabilityUri: uri, TaiList: []models.Tai{notifyTestTai("000001")},
		}, "amf-a")
		if w.Code != http.StatusBadRequest {
			t.Errorf("%q: want 400, got %d", uri, w.Code)
		}
	}
	if len(factory.NssfConfig.Subscriptions) != 0 {
		t.Errorf("no subscription may be stored for a bad URI")
	}
}

func TestCapKeyIgnoresURISpelling(t *testing.T) {
	a, _ := validCallbackURI("http://Amf.Example.:8000/cb")
	b, _ := validCallbackURI("http://amf.example:9000/other")
	if capKey("", a) != capKey("", b) {
		t.Fatalf("spellings of one host must share a bucket: %q vs %q", capKey("", a), capKey("", b))
	}
	if capKey("amf-a", a) != capKey("amf-a", b) || capKey("amf-a", a) == capKey("amf-b", a) {
		t.Fatal("with a known owner the bucket is the owner, not the URI")
	}
}
