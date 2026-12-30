package processor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/free5gc/nssf/internal/logger"
	"github.com/free5gc/nssf/internal/util"
	"github.com/free5gc/nssf/pkg/factory"
	"github.com/free5gc/openapi/models"
)

const (
	notifyTimeout       = 5 * time.Second
	maxNotifyInFlight   = 32
	maxNotifyPerHost    = 4
	maxNotifyHostsTable = 1024
)

var (
	notifySlots = make(chan struct{}, maxNotifyInFlight)
	hostGate    = struct {
		sync.Mutex
		inFlight map[string]int
	}{inFlight: map[string]int{}}

	notifyClient = &http.Client{
		Timeout: notifyTimeout,
		Transport: &http.Transport{
			// Callback targets are subscriber-chosen: never go through an environment proxy.
			Proxy:               nil,
			DialContext:         (&net.Dialer{Timeout: notifyTimeout, Control: rejectUnsafeAddress}).DialContext,
			TLSHandshakeTimeout: notifyTimeout,
			DisableKeepAlives:   true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
)

// rejectUnsafeAddress runs on the resolved address of every connection, so it also covers DNS
// rebinding. Loopback and private ranges stay allowed because NFs commonly use them; link-local
// (which includes cloud metadata endpoints), unspecified and multicast addresses are refused.
var cloudMetadataAddrs = map[string]bool{"100.100.100.200": true, "fd00:ec2::254": true}

func rejectUnsafeAddress(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if ip == nil || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() ||
		cloudMetadataAddrs[ip.String()] {
		return fmt.Errorf("notification address %q is not allowed", host)
	}
	return nil
}

// capKey is the bucket a delivery counts against: the subscribing NF when known, so one NF
// cannot starve another by spreading callbacks over URI spellings, else the normalized host.
func capKey(owner string, target *url.URL) string {
	if owner != "" {
		return "nf:" + owner
	}
	return "host:" + strings.ToLower(strings.TrimSuffix(target.Hostname(), "."))
}

func reserveHost(host string) bool {
	hostGate.Lock()
	defer hostGate.Unlock()
	if hostGate.inFlight[host] >= maxNotifyPerHost ||
		(hostGate.inFlight[host] == 0 && len(hostGate.inFlight) >= maxNotifyHostsTable) {
		return false
	}
	hostGate.inFlight[host]++
	return true
}

func releaseHost(host string) {
	hostGate.Lock()
	defer hostGate.Unlock()
	if hostGate.inFlight[host]--; hostGate.inFlight[host] <= 0 {
		delete(hostGate.inFlight, host)
	}
}

// validCallbackURI reports whether uri is an absolute http(s) URI with a host.
func validCallbackURI(uri string) (*url.URL, bool) {
	u, err := url.Parse(uri)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, false
	}
	return u, true
}

type availabilityNotification struct {
	uri   string
	owner string
	body  models.Nssf_NSSAIAvail_NssfEventNotification
}

// changedAvailability returns the per-TAI availability of every TAI whose supported
// S-NSSAI list differs between previous and current. A TAI that is only in previous is
// reported with an empty list.
func changedAvailability(
	previous, current []models.Nssf_NSSAIAvail_SupportedNssaiAvailabilityData,
) []models.Nssf_NSSAIAvail_AuthorizedNssaiAvailabilityData {
	var changed []models.Nssf_NSSAIAvail_AuthorizedNssaiAvailabilityData
	find := func(list []models.Nssf_NSSAIAvail_SupportedNssaiAvailabilityData, tai models.Tai) (
		models.Nssf_NSSAIAvail_SupportedNssaiAvailabilityData, bool,
	) {
		for _, s := range list {
			if s.Tai != nil && reflect.DeepEqual(*s.Tai, tai) {
				return s, true
			}
		}
		return models.Nssf_NSSAIAvail_SupportedNssaiAvailabilityData{}, false
	}
	add := func(tai models.Tai, supported []models.ExtSnssai) {
		changed = append(changed, models.Nssf_NSSAIAvail_AuthorizedNssaiAvailabilityData{
			Tai:                  &tai,
			SupportedSnssaiList:  supported,
			RestrictedSnssaiList: util.GetRestrictedSnssaiListFromConfig(tai),
		})
	}

	for _, cur := range current {
		if cur.Tai == nil {
			continue
		}
		prev, ok := find(previous, *cur.Tai)
		if !ok || !reflect.DeepEqual(prev.SupportedSnssaiList, cur.SupportedSnssaiList) {
			add(*cur.Tai, cur.SupportedSnssaiList)
		}
	}
	for _, prev := range previous {
		if prev.Tai == nil {
			continue
		}
		if _, ok := find(current, *prev.Tai); !ok {
			add(*prev.Tai, nil)
		}
	}
	return changed
}

// collectNotifications returns one notification per live subscription, other than the
// changing NF's own, that covers at least one changed TAI. Expired subscriptions are removed.
func collectNotifications(
	changedBy string, changed []models.Nssf_NSSAIAvail_AuthorizedNssaiAvailabilityData, now time.Time,
) []availabilityNotification {
	if len(changed) == 0 {
		return nil
	}

	factory.NssfConfig.Lock()
	defer factory.NssfConfig.Unlock()

	var out []availabilityNotification
	live := factory.NssfConfig.Subscriptions[:0]
	for _, sub := range factory.NssfConfig.Subscriptions {
		data := sub.SubscriptionData
		if data != nil && data.Expiry != nil && !data.Expiry.IsZero() && !data.Expiry.After(now) {
			continue
		}
		live = append(live, sub)
		if data == nil || data.NfNssaiAvailabilityUri == "" || (changedBy != "" && sub.OwnerNfId == changedBy) {
			continue
		}

		var covered []models.Nssf_NSSAIAvail_AuthorizedNssaiAvailabilityData
		for _, a := range changed {
			for _, tai := range data.TaiList {
				if reflect.DeepEqual(*a.Tai, tai) {
					covered = append(covered, a)
					break
				}
			}
		}
		if len(covered) > 0 {
			out = append(out, availabilityNotification{
				uri:   data.NfNssaiAvailabilityUri,
				owner: sub.OwnerNfId,
				body: models.Nssf_NSSAIAvail_NssfEventNotification{
					SubscriptionId:                  sub.SubscriptionId,
					AuthorizedNssaiAvailabilityData: covered,
				},
			})
		}
	}
	factory.NssfConfig.Subscriptions = live
	return out
}

// notifyAvailabilityChange sends the notifications for a change made by NF changedBy.
// Delivery is asynchronous and bounded, so it never delays the request that caused it.
func (p *Processor) notifyAvailabilityChange(
	changedBy string, previous, current []models.Nssf_NSSAIAvail_SupportedNssaiAvailabilityData,
) {
	// An NF's report is only a trigger: ignore TAIs the operator has not configured.
	var changed []models.Nssf_NSSAIAvail_AuthorizedNssaiAvailabilityData
	for _, a := range changedAvailability(previous, current) {
		if util.CheckSupportedTa(*a.Tai) {
			changed = append(changed, a)
		}
	}
	for _, n := range collectNotifications(changedBy, changed, time.Now()) {
		target, ok := validCallbackURI(n.uri)
		if !ok {
			logger.NssaiavailLog.Warnf("Subscription %s has an unusable notification URI", n.body.SubscriptionId)
			continue
		}
		host := capKey(n.owner, target)
		if !reserveHost(host) {
			logger.NssaiavailLog.Warnf("Dropping NSSAI availability notification for subscription %s: "+
				"too many deliveries to %s in flight", n.body.SubscriptionId, host)
			continue
		}
		select {
		case notifySlots <- struct{}{}:
			go func() {
				defer func() { <-notifySlots; releaseHost(host) }()
				sendNotification(n)
			}()
		default:
			releaseHost(host)
			logger.NssaiavailLog.Warnf("Dropping NSSAI availability notification for subscription %s: "+
				"too many deliveries in flight", n.body.SubscriptionId)
		}
	}
}

func sendNotification(n availabilityNotification) {
	payload, err := json.Marshal(n.body)
	if err != nil {
		logger.NssaiavailLog.Errorf("Marshal NSSAI availability notification: %+v", err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), notifyTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.uri, bytes.NewReader(payload))
	if err != nil {
		logger.NssaiavailLog.Errorf("Build NSSAI availability notification: %+v", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := notifyClient.Do(req)
	if err != nil {
		logger.NssaiavailLog.Warnf("Send NSSAI availability notification for subscription %s: %+v",
			n.body.SubscriptionId, err)
		return
	}
	defer func() {
		if cerr := resp.Body.Close(); cerr != nil {
			logger.NssaiavailLog.Warnf("Close notification response body: %+v", cerr)
		}
	}()
	if resp.StatusCode/100 != 2 {
		logger.NssaiavailLog.Warnf("NSSAI availability notification for subscription %s returned %d",
			n.body.SubscriptionId, resp.StatusCode)
	}
}
