package hostcompat

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

// ErrNoCompatibleArtifact marks deterministic selection failure (CLI exit 3).
var ErrNoCompatibleArtifact = errors.New("no compatible artifact")

// ArtifactCandidate is one catalog artifact variant offered to the selector.
type ArtifactCandidate struct {
	Variant          string
	HostRequirements HostRequirements
	Order            int
}

// Rejection explains why one candidate was not chosen or not usable.
type Rejection struct {
	Variant  string   `json:"variant"`
	Order    int      `json:"order"`
	Unmet    []string `json:"unmet,omitempty"`
	Selected bool     `json:"selected,omitempty"`
}

// Selection is the deterministic outcome for one asset's artifact list.
type Selection struct {
	Host     HostProfile `json:"host"`
	Chosen   *ArtifactCandidate
	ChosenID string      `json:"chosen,omitempty"`
	Rejected []Rejection `json:"rejected,omitempty"`
}

// SelectionError carries the host profile and all per-variant unmet
// constraints so the CLI can print actionable exit-3 diagnostics.
type SelectionError struct {
	AssetID  string
	Host     HostProfile
	Rejected []Rejection
}

func (e *SelectionError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "no compatible artifact for %s: host %s", e.AssetID, e.Host.Describe())
	for _, r := range e.Rejected {
		fmt.Fprintf(&b, "; %s: %s", r.Variant, strings.Join(r.Unmet, ", "))
	}
	return b.String()
}

func (e *SelectionError) Unwrap() error { return ErrNoCompatibleArtifact }

// SelectArtifact deterministically chooses the oldest compatible artifact:
// filter by os/arch/libc/kernel/glibcxx, then order by lowest libc min_version,
// lowest kernel_min, lowest glibcxx_max requirement, and catalog order.
// Unknown host fields fail closed for any requirement that needs them.
func SelectArtifact(assetID string, host HostProfile, candidates []ArtifactCandidate) (*Selection, error) {
	sel := &Selection{Host: host}
	type scored struct {
		cand    ArtifactCandidate
		libc    Version
		kernel  Version
		glibcxx Version
		origIdx int
	}
	var ok []scored
	for i, c := range candidates {
		if verr := ValidateHostRequirements(c.HostRequirements); verr != nil {
			sel.Rejected = append(sel.Rejected, Rejection{
				Variant: c.Variant, Order: candidateOrder(c, i),
				Unmet: []string{"invalid host_requirements: " + verr.Error()},
			})
			continue
		}
		unmet := UnmetConstraints(host, c.HostRequirements)
		if len(unmet) > 0 {
			sel.Rejected = append(sel.Rejected, Rejection{Variant: c.Variant, Order: candidateOrder(c, i), Unmet: unmet})
			continue
		}
		s := scored{cand: c, origIdx: i}
		if c.HostRequirements.Libc != nil && c.HostRequirements.Libc.MinVersion != "" {
			s.libc, _ = ParseVersion(c.HostRequirements.Libc.MinVersion)
		}
		if c.HostRequirements.KernelMin != "" {
			s.kernel, _ = ParseVersion(c.HostRequirements.KernelMin)
		}
		if c.HostRequirements.GLIBCXXMax != nil && *c.HostRequirements.GLIBCXXMax != "" {
			s.glibcxx, _ = ParseVersion(*c.HostRequirements.GLIBCXXMax)
		}
		ok = append(ok, s)
	}
	if len(ok) == 0 {
		if len(sel.Rejected) == 0 {
			sel.Rejected = []Rejection{}
		}
		sort.SliceStable(sel.Rejected, func(i, j int) bool { return sel.Rejected[i].Order < sel.Rejected[j].Order })
		return sel, &SelectionError{AssetID: assetID, Host: host, Rejected: sel.Rejected}
	}
	sort.SliceStable(ok, func(i, j int) bool {
		if cmp := compareRequirementVersion(ok[i].libc, ok[j].libc); cmp != 0 {
			return cmp < 0
		}
		if cmp := compareRequirementVersion(ok[i].kernel, ok[j].kernel); cmp != 0 {
			return cmp < 0
		}
		if cmp := compareRequirementVersion(ok[i].glibcxx, ok[j].glibcxx); cmp != 0 {
			return cmp < 0
		}
		oi, oj := candidateOrder(ok[i].cand, ok[i].origIdx), candidateOrder(ok[j].cand, ok[j].origIdx)
		if oi != oj {
			return oi < oj
		}
		return ok[i].origIdx < ok[j].origIdx
	})
	chosen := ok[0].cand
	chosenOrder := candidateOrder(chosen, ok[0].origIdx)
	sel.Chosen = &chosen
	sel.ChosenID = chosen.Variant
	sel.Rejected = append(sel.Rejected, Rejection{Variant: chosen.Variant, Order: chosenOrder, Selected: true})
	for _, s := range ok[1:] {
		sel.Rejected = append(sel.Rejected, Rejection{
			Variant: s.cand.Variant,
			Order:   candidateOrder(s.cand, s.origIdx),
			Unmet:   []string{"not the oldest compatible artifact"},
		})
	}
	// Mark the chosen variant also in the rejected/skipped list order as
	// catalog order for stable human output, with selected=true entries first
	// when callers split on Selected.
	sort.SliceStable(sel.Rejected, func(i, j int) bool {
		if sel.Rejected[i].Selected != sel.Rejected[j].Selected {
			return sel.Rejected[i].Selected
		}
		return sel.Rejected[i].Order < sel.Rejected[j].Order
	})
	return sel, nil
}

func candidateOrder(c ArtifactCandidate, idx int) int {
	if c.Order > 0 {
		return c.Order
	}
	return idx + 1
}

func compareRequirementVersion(a, b Version) int {
	// Missing requirement ("any") sorts as 0 so data/portable variants are
	// preferred over those demanding a specific host version.
	return CompareVersions(a, b)
}

// UnmetConstraints returns a deterministic list of host constraints that an
// artifact's requirements do not satisfy. An empty slice means compatible.
func UnmetConstraints(host HostProfile, req HostRequirements) []string {
	var unmet []string
	if req.OS != "any" {
		if host.OS == "" || host.OS != req.OS {
			unmet = append(unmet, fmt.Sprintf("os: requires %s, host is %s", req.OS, describeOrUnknown(host.OS)))
		}
	}
	if req.Arch != "any" {
		if host.Arch == "" || host.Arch != req.Arch {
			unmet = append(unmet, fmt.Sprintf("arch: requires %s, host is %s", req.Arch, describeOrUnknown(host.Arch)))
		}
	}
	if req.Libc != nil {
		hostType := host.LibcType
		if hostType == "" || hostType == "unknown" {
			unmet = append(unmet, fmt.Sprintf("libc: requires %s >= %s, host libc is unknown", req.Libc.Type, req.Libc.MinVersion))
		} else if hostType != req.Libc.Type {
			unmet = append(unmet, fmt.Sprintf("libc: requires %s, host is %s", req.Libc.Type, hostType))
		} else if req.Libc.MinVersion != "" {
			if host.LibcVersion == "" {
				unmet = append(unmet, fmt.Sprintf("libc: requires %s >= %s, host %s version is unknown", req.Libc.Type, req.Libc.MinVersion, hostType))
			} else {
				hv, herr := ParseVersion(host.LibcVersion)
				rv, rerr := ParseVersion(req.Libc.MinVersion)
				if herr != nil || rerr != nil || CompareVersions(hv, rv) < 0 {
					unmet = append(unmet, fmt.Sprintf("libc: requires %s >= %s, host has %s %s", req.Libc.Type, req.Libc.MinVersion, hostType, host.LibcVersion))
				}
			}
		}
	}
	if req.GLIBCXXMax != nil && *req.GLIBCXXMax != "" {
		if host.GLIBCXXMax == "" {
			unmet = append(unmet, fmt.Sprintf("glibcxx: requires >= %s, host libstdc++ version is unknown", *req.GLIBCXXMax))
		} else {
			hv, herr := ParseVersion(host.GLIBCXXMax)
			rv, rerr := ParseVersion(*req.GLIBCXXMax)
			if herr != nil || rerr != nil || CompareVersions(hv, rv) < 0 {
				unmet = append(unmet, fmt.Sprintf("glibcxx: requires >= %s, host has %s", *req.GLIBCXXMax, host.GLIBCXXMax))
			}
		}
	}
	if req.KernelMin != "" {
		if host.Kernel == "" {
			unmet = append(unmet, fmt.Sprintf("kernel: requires >= %s, host kernel is unknown", req.KernelMin))
		} else {
			hv, herr := ParseVersion(host.Kernel)
			rv, rerr := ParseVersion(req.KernelMin)
			if herr != nil || rerr != nil || CompareVersions(hv, rv) < 0 {
				unmet = append(unmet, fmt.Sprintf("kernel: requires >= %s, host has %s", req.KernelMin, host.Kernel))
			}
		}
	}
	return unmet
}

func describeOrUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}
