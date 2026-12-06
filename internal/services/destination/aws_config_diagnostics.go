package destination

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	"microserver/internal/services/linkgen"
)

type awsComparableRow struct {
	id   uint
	link string
}

type awsRowRejection struct {
	id     uint
	reason string
}

type awsConfigMatchReport struct {
	sameMode, wrongMode int
	comparable          []awsComparableRow
	rejected            []awsRowRejection
}

func (r *awsConfigMatchReport) reject(id uint, reason string) {
	r.rejected = append(r.rejected, awsRowRejection{id, reason})
}

func (r awsConfigMatchReport) noMatch(total int, addresses map[string]bool, in AWSConfigsRequest) error {
	mode := "عادی"
	if in.Ads {
		mode = "Ads"
	}
	expected := make([]awsMatchDetails, 0, len(in.Configs))
	endpoints := map[string]bool{}
	for _, config := range in.Configs {
		details := matchDetails(config.Link, in)
		expected = append(expected, details)
		endpoints[fmt.Sprintf("%s/%d", details.kind, details.port)] = true
	}
	for _, row := range r.comparable {
		r.reject(row.id, matchDetails(row.link, in).reason(expected))
	}
	slices.SortFunc(r.rejected, func(a, b awsRowRejection) int { return cmp.Compare(a.id, b.id) })
	var details []string
	for _, row := range r.rejected[:min(len(r.rejected), 8)] {
		details = append(details, fmt.Sprintf("#%d %s", row.id, row.reason))
	}
	if remaining := len(r.rejected) - len(details); remaining > 0 {
		details = append(details, fmt.Sprintf("و %d رکورد دیگر", remaining))
	}
	if len(details) == 0 {
		details = append(details, "رکوردی با آدرس‌های مورد انتظار پیدا نشد")
	}
	return fmt.Errorf("هیچ کانفیگ منتشرشده‌ای تطبیق پیدا نکرد (%s). آدرس فعلی %q، آخرین آدرس منتشرشده %q، آدرس‌های بررسی‌شده %q. از %d رکورد مقصد، %d رکورد با آدرس و نوع انتشار مورد انتظار و %d رکورد با همان آدرس و نوع انتشار متفاوت پیدا شد. کانفیگ‌های فعلی %d (%s). جزئیات رکوردها: %s",
		mode, in.CurrentAddress, in.PreviousAddress, slices.Sorted(maps.Keys(addresses)), total, r.sameMode, r.wrongMode, len(in.Configs), strings.Join(slices.Sorted(maps.Keys(endpoints)), ", "), strings.Join(details, "، "))
}

type awsMatchDetails struct {
	kind, identity string
	port           int
}

func matchDetails(raw string, in AWSConfigsRequest) awsMatchDetails {
	kind := "JSON"
	if !strings.HasPrefix(raw, "{") {
		kind, _, _ = strings.Cut(raw, "://")
	}
	identity, port, _ := linkgen.ConfigSlot(raw, in.CurrentAddress, in.PreviousAddress)
	return awsMatchDetails{kind, identity, port}
}

func (d awsMatchDetails) reason(expected []awsMatchDetails) string {
	samePort, sameKind := false, false
	for _, want := range expected {
		if d.port != want.port {
			continue
		}
		samePort = true
		if d.kind != want.kind {
			continue
		}
		sameKind = true
		if d.identity != "" && d.identity == want.identity {
			return fmt.Sprintf("%s/%d، تنظیمات اتصال متفاوت است", d.kind, d.port)
		}
	}
	if sameKind {
		return fmt.Sprintf("%s/%d، اطلاعات کاربر یا مسیر متفاوت است", d.kind, d.port)
	}
	if samePort {
		return fmt.Sprintf("%s/%d، فرمت یا پروتکل متفاوت است", d.kind, d.port)
	}
	return fmt.Sprintf("%s/%d، پورت متفاوت است", d.kind, d.port)
}
