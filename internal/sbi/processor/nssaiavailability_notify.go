package processor

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"time"

	"github.com/free5gc/nssf/internal/logger"
	"github.com/free5gc/nssf/internal/util"
	"github.com/free5gc/nssf/pkg/factory"
	"github.com/free5gc/openapi/models"
)

const (
	notifyTimeout     = 5 * time.Second
	maxNotifyInFlight = 32
)

var (
	notifySlots  = make(chan struct{}, maxNotifyInFlight)
	notifyClient = &http.Client{
		Timeout: notifyTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
)

type availabilityNotification struct {
	uri  string
	body models.Nssf_NSSAIAvail_NssfEventNotification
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
				uri: data.NfNssaiAvailabilityUri,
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
	changed := changedAvailability(previous, current)
	for _, n := range collectNotifications(changedBy, changed, time.Now()) {
		select {
		case notifySlots <- struct{}{}:
			go func() {
				defer func() { <-notifySlots }()
				sendNotification(n)
			}()
		default:
			logger.NssaiavailLog.Warnf("Dropping NSSAI availability notification for subscription %s: "+
				"too many deliveries in flight", n.body.SubscriptionId)
		}
	}
}

func sendNotification(n availabilityNotification) {
	target, err := url.Parse(n.uri)
	if err != nil || (target.Scheme != "http" && target.Scheme != "https") || target.Host == "" {
		logger.NssaiavailLog.Warnf("Subscription %s has an unusable notification URI", n.body.SubscriptionId)
		return
	}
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
