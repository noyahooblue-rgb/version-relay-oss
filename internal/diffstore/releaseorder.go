package diffstore

// 0.9.4: the order of 正式版本 follows the day a batch goes live, which is
// what the batch names say. An independent batch is named after that day
// (20261228, a letter may follow); the batch of a month is P + year and
// month (P2701) and tells no day, so among the batches of its month it
// goes by which was pushed to JFrog first. The order serves suggestions,
// lists and the home page only; what is compared a person decides.

import (
	"regexp"
	"slices"
	"strings"
	"time"
)

var (
	dayBatchRe   = regexp.MustCompile(`^(\d{8})(?:\D|$)`)
	monthBatchRe = regexp.MustCompile(`^[Pp](\d{2})(0[1-9]|1[0-2])(?:\D|$)`)
)

// batchDay is the date an independent batch is named after, YYYYMMDD.
func batchDay(batch string) string {
	if m := dayBatchRe.FindStringSubmatch(batch); m != nil {
		if _, err := time.Parse("20060102", m[1]); err == nil {
			return m[1]
		}
	}
	return ""
}

// batchMonth is the month of a monthly batch, YYYYMM.
func batchMonth(batch string) string {
	if m := monthBatchRe.FindStringSubmatch(batch); m != nil {
		return "20" + m[1] + m[2]
	}
	return ""
}

// Release is one 正式版本 to be put in order. Times are Unix nanoseconds;
// Pushed is 0 as long as it was not pushed to JFrog.
type Release struct {
	Rel    string
	Batch  string
	Pushed int64
	Sealed int64
	Name   VersionOrder // decides between versions sealed together
	Seq    int64
}

func (r Release) when() int64 {
	if r.Pushed != 0 {
		return r.Pushed
	}
	return r.Sealed
}

// OrderReleases sorts releases of one sub-version, the oldest first. Every
// batch gets one date before anything is compared: deciding pair by pair
// ("same month: by push, else by date") would contradict itself.
func OrderReleases(list []Release) {
	first := map[string]Release{} // earliest push and seal of a batch
	for _, r := range list {
		f, ok := first[r.Batch]
		if !ok {
			first[r.Batch] = r
			continue
		}
		if r.Pushed != 0 && (f.Pushed == 0 || r.Pushed < f.Pushed) {
			f.Pushed = r.Pushed
		}
		f.Sealed = min(f.Sealed, r.Sealed)
		first[r.Batch] = f
	}
	type place struct {
		day  string
		slot int // on its day: independent batches, then the monthly one
	}
	at := map[string]place{}
	for b, f := range first {
		if d := batchDay(b); d != "" {
			at[b] = place{day: d}
		} else if batchMonth(b) == "" {
			at[b] = place{day: time.Unix(0, f.when()).Format("20060102")}
		}
	}
	for b, f := range first {
		month := batchMonth(b)
		if month == "" {
			continue
		}
		p := place{day: month + "00"}
		for o, of := range first {
			if d := batchDay(o); strings.HasPrefix(d, month) && of.when() < f.when() && d > p.day {
				p = place{day: d, slot: 1}
			}
		}
		at[b] = p
	}
	cmp := func(a, b int64) int {
		switch {
		case a < b:
			return -1
		case a > b:
			return 1
		}
		return 0
	}
	slices.SortStableFunc(list, func(a, b Release) int {
		pa, pb := at[a.Batch], at[b.Batch]
		if c := strings.Compare(pa.day, pb.day); c != 0 {
			return c
		}
		if pa.slot != pb.slot {
			return pa.slot - pb.slot
		}
		if a.Batch != b.Batch {
			if c := cmp(first[a.Batch].when(), first[b.Batch].when()); c != 0 {
				return c
			}
			return strings.Compare(a.Batch, b.Batch)
		}
		if c := cmp(a.when(), b.when()); c != 0 {
			return c
		}
		if c := CompareVersionOrder(a.Name, b.Name); c != 0 {
			return c
		}
		if c := cmp(a.Seq, b.Seq); c != 0 {
			return c
		}
		return strings.Compare(a.Rel, b.Rel)
	})
}

// sameMonthUnsure: the names cannot say which of two batches goes live
// first, because one is a monthly batch and the other lies in its month.
func sameMonthUnsure(a, b string) bool {
	ma, mb := batchMonth(a), batchMonth(b)
	return ma != "" && strings.HasPrefix(batchDay(b), ma) || mb != "" && strings.HasPrefix(batchDay(a), mb)
}
