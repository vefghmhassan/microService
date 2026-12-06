package orchestrator

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"microserver/internal/models"
	"microserver/internal/services/destination"
	"microserver/internal/services/linkgen"
)

type awsConfigNumber struct {
	key  string
	port int
}

func awsConfigSlot(s *models.Server, link string) (awsConfigNumber, error) {
	key, port, err := linkgen.ConfigSlot(strings.TrimSpace(link), LinkHost(s), s.PublicIP(), s.UploadedIP)
	return awsConfigNumber{key, port}, err
}

func awsConfigSlots(s *models.Server, links []string) ([]awsConfigNumber, error) {
	slots := make([]awsConfigNumber, 0, len(links))
	seen := map[string]int{}
	for _, link := range links {
		slot, err := awsConfigSlot(s, link)
		if err != nil {
			return nil, err
		}
		seen[slot.key]++
		if seen[slot.key] > 1 {
			slot.key = fmt.Sprintf("%s/%d", slot.key, seen[slot.key])
		}
		slots = append(slots, slot)
	}
	return slots, nil
}

func (c awsConfigSet) urls() []string {
	urls := make([]string, 0, len(c.direct)+len(c.clean))
	for _, group := range [][]linkgen.Link{c.direct, c.clean} {
		for _, link := range group {
			urls = append(urls, link.URL)
		}
	}
	return urls
}

func (o *Orchestrator) awsConfigNumberLock(id uint) func() {
	value, _ := o.awsConfigLocks.LoadOrStore(id, &sync.Mutex{})
	lock := value.(*sync.Mutex)
	lock.Lock()
	return lock.Unlock
}

func readAWSConfigNumbers(raw string) (map[string]int, error) {
	numbers := make(map[string]int)
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &numbers); err != nil || numbers == nil {
			return nil, errors.New("شماره‌گذاری ذخیره‌شدهٔ کانفیگ‌های AWS نامعتبر است")
		}
	}
	return numbers, nil
}

// Number every known config once. New clients get the next unused number,
// even when an older client has since left the panel.
func addAWSConfigNumbers(numbers map[string]int, slots []awsConfigNumber) bool {
	last := 0
	for _, n := range numbers {
		last = max(last, n)
	}
	before := len(numbers)
	ordered := slices.Clone(slots)
	slices.SortFunc(ordered, func(a, b awsConfigNumber) int {
		return cmp.Or(cmp.Compare(a.port, b.port), cmp.Compare(a.key, b.key))
	})
	for _, slot := range ordered {
		if numbers[slot.key] == 0 {
			last++
			numbers[slot.key] = last
		}
	}
	return before != len(numbers)
}

func (o *Orchestrator) extendAWSConfigNumbers(s *models.Server, slots []awsConfigNumber) (string, map[string]int, error) {
	unlock := o.awsConfigNumberLock(s.ID)
	defer unlock()
	var current models.Server
	if err := o.DB.Select("name", "aws_config_numbers").First(&current, s.ID).Error; err != nil {
		return "", nil, err
	}
	numbers, err := readAWSConfigNumbers(current.AWSConfigNumbers)
	if err != nil {
		return "", nil, err
	}
	if addAWSConfigNumbers(numbers, slots) {
		raw, err := json.Marshal(numbers)
		if err != nil {
			return "", nil, err
		}
		if err := o.DB.Model(s).UpdateColumn("aws_config_numbers", string(raw)).Error; err != nil {
			return "", nil, err
		}
	}
	return current.Name, numbers, nil
}

func (o *Orchestrator) nameAWSConfigLinks(s *models.Server, configs *awsConfigSet) error {
	slots, err := awsConfigSlots(s, configs.urls())
	if err != nil {
		return err
	}
	base, numbers, err := o.extendAWSConfigNumbers(s, slots)
	if err != nil {
		return err
	}
	nameByURL := make(map[string]string, len(slots))
	orderByName := make(map[string]int, len(slots))
	i := 0
	for _, group := range [][]linkgen.Link{configs.direct, configs.clean} {
		for j := range group {
			old := group[j].URL
			number := numbers[slots[i].key]
			name := fmt.Sprintf("%s-%d", base, number)
			i++
			u, err := linkgen.WithDisplayName(old, name)
			if err != nil {
				return err
			}
			group[j].Name, group[j].URL = name, u
			nameByURL[old] = name
			orderByName[name] = number
		}
		slices.SortStableFunc(group, func(a, b linkgen.Link) int { return cmp.Compare(orderByName[a.Name], orderByName[b.Name]) })
	}
	for i := range configs.tests {
		if name := nameByURL[configs.tests[i].url]; name != "" {
			configs.tests[i].name = name
		}
	}
	return nil
}

func (o *Orchestrator) awsRawConfigSet(ctx context.Context, s *models.Server) (awsConfigSet, error) {
	remote, panel, err := o.RemoteFor(ctx, s)
	if err != nil {
		return awsConfigSet{}, awsSSHError(err)
	}
	defer remote.Close()
	return o.awsConfigLinks(ctx, panel, s)
}

func (o *Orchestrator) numberAWSUploads(ctx context.Context, s *models.Server, links []string) (string, []int, error) {
	slots, err := awsConfigSlots(s, links)
	if err != nil {
		return "", nil, err
	}
	all := slots
	if s.AWSConfigNumbers == "{}" {
		// Establish the order from the full server, including clients which
		// are visible in 3x-ui but whose inbound is not selected for upload.
		configs, err := o.awsRawConfigSet(ctx, s)
		if err != nil {
			return "", nil, err
		}
		visible, err := awsConfigSlots(s, configs.urls())
		if err != nil {
			return "", nil, err
		}
		all = append(slices.Clone(slots), visible...)
	}
	base, numbers, err := o.extendAWSConfigNumbers(s, all)
	if err != nil {
		return "", nil, err
	}
	return base, awsNumbers(slots, numbers), nil
}

func awsNumbers(slots []awsConfigNumber, numbers map[string]int) []int {
	ordinals := make([]int, 0, len(slots))
	for _, slot := range slots {
		ordinals = append(ordinals, numbers[slot.key])
	}
	return ordinals
}

func awsDestinationConfigs(s *models.Server, links []string, ordinals []int, base string, ads, both bool) ([]destination.AWSConfig, error) {
	base = AdsBaseName(base, ads, both)
	var entries []destination.AWSConfig
	for i, link := range links {
		if strings.HasPrefix(link, "ss://") || strings.HasPrefix(link, "hysteria2://") || strings.HasPrefix(link, "hy2://") {
			var err error
			link, err = linkgen.ClientJSON(link)
			if err != nil {
				return nil, err
			}
		}
		entries = append(entries, destination.AWSConfig{
			Key: awsDestKey(s, ordinals[i], ads), Name: fmt.Sprintf("%s-%d", base, ordinals[i]), Link: link,
		})
	}
	return entries, nil
}

func awsDestKey(s *models.Server, number int, ads bool) string {
	owner := sha256.Sum256([]byte(firstNonEmpty(s.AWSIdentity, fmt.Sprintf("local/%d", s.ID))))
	return fmt.Sprintf("aws/%s/%d/%t", hex.EncodeToString(owner[:]), number, ads)
}

func destinationMoveCountry(s *models.Server) string {
	if s.IsAWS() && s.AWSConfigNumbers != "" {
		// The destination interprets a country on an address move as a
		// request to rewrite display names. An empty country preserves them.
		return ""
	}
	return s.Country
}

// ValidAWSDisplayName also leaves room for the ads and config-number suffixes.
func ValidAWSDisplayName(name string) bool {
	return name != "" && utf8.ValidString(name) && utf8.RuneCountInString(name) <= 80 && !strings.ContainsFunc(name, unicode.IsControl)
}
