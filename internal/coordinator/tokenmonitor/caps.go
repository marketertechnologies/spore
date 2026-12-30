package tokenmonitor

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// Env vars that override the caps of one coordinator.
const (
	SoftCapEnv  = "SPORE_COORDINATOR_TOKEN_SOFT"
	WrapCapEnv  = "SPORE_COORDINATOR_TOKEN_WRAP"
	ForceCapEnv = "SPORE_COORDINATOR_TOKEN_FORCE"
)

// CapSettings are the caps as spore.toml writes them; "" is unset.
type CapSettings struct {
	Soft, Wrap, Force string
}

// Caps are token caps in tokens.
type Caps struct {
	Soft, Wrap, Force int
}

var defaultCaps = Caps{Soft: DefaultSoftCap, Wrap: DefaultHardCap, Force: DefaultForceCap}

// ResolveCaps layers, per cap, the env var over file over the default,
// and derives unset caps (see fillCaps). The caps returned are always
// usable; the error names every setting that was ignored.
func ResolveCaps(file CapSettings) (Caps, error) {
	var errs []error
	pick := func(env, key, fromFile string) int {
		picked := 0
		for _, s := range [][2]string{{"$" + env, os.Getenv(env)}, {"spore.toml [coordinator] " + key, fromFile}} {
			name, value := s[0], s[1]
			if value == "" {
				continue
			}
			n, err := strconv.Atoi(strings.ReplaceAll(value, "_", ""))
			if err != nil || n <= 0 {
				errs = append(errs, fmt.Errorf("%s = %q ignored: want a positive integer", name, value))
				continue
			}
			if picked == 0 {
				picked = n
			}
		}
		return picked
	}
	set := Caps{
		Soft:  pick(SoftCapEnv, "token_soft", file.Soft),
		Wrap:  pick(WrapCapEnv, "token_wrap", file.Wrap),
		Force: pick(ForceCapEnv, "token_force", file.Force),
	}
	caps := fillCaps(set)
	if caps.ordered() {
		return caps, errors.Join(errs...)
	}
	// A cap set below the default force most likely means a small
	// context window, which the default caps would overshoot. A value
	// within the soft gap is more likely a units typo (750 for 750000)
	// and would force a wrap on every turn.
	lowest := DefaultForceCap
	for _, v := range []int{set.Soft, set.Wrap, set.Force} {
		if v > DefaultForceCap-DefaultSoftCap {
			lowest = min(lowest, v)
		}
	}
	safe := capsBelow(lowest)
	errs = append(errs, fmt.Errorf("token caps need soft < wrap < force, got %d / %d / %d: using %d / %d / %d",
		caps.Soft, caps.Wrap, caps.Force, safe.Soft, safe.Wrap, safe.Force))
	return safe, errors.Join(errs...)
}

func (c Caps) ordered() bool {
	return c.Soft > 0 && c.Soft < c.Wrap && c.Wrap < c.Force
}

// fillCaps completes set, where 0 is unset; a set cap is never changed.
// A set force moves the unset caps with it. An unset soft also stays
// under a lower wrap.
func fillCaps(set Caps) Caps {
	base := defaultCaps
	if set.Force > 0 {
		base = capsBelow(set.Force)
	}
	c := set
	if c.Force == 0 {
		c.Force = base.Force
	}
	if c.Wrap == 0 {
		c.Wrap = base.Wrap
	}
	if c.Soft == 0 {
		c.Soft = base.Soft
		if c.Soft >= c.Wrap {
			c.Soft = below(c.Wrap, DefaultHardCap-DefaultSoftCap, DefaultSoftCap, DefaultHardCap)
		}
	}
	return c
}

// capsBelow puts soft and wrap under force at the default gaps, or in
// the default proportions when force is too small to take the gaps.
func capsBelow(force int) Caps {
	if force > DefaultForceCap-DefaultSoftCap {
		return Caps{
			Soft:  force - (DefaultForceCap - DefaultSoftCap),
			Wrap:  force - (DefaultForceCap - DefaultHardCap),
			Force: force,
		}
	}
	return Caps{
		Soft:  force * DefaultSoftCap / DefaultForceCap,
		Wrap:  force * DefaultHardCap / DefaultForceCap,
		Force: force,
	}
}

// below is limit minus gap, or limit*num/den when the gap would leave
// nothing.
func below(limit, gap, num, den int) int {
	if limit > gap {
		return limit - gap
	}
	return limit * num / den
}
