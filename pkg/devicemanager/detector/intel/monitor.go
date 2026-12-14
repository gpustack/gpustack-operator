package intel

import (
	"math"
	"time"

	"gpustack.ai/gpustack/binding/zes"
)

const (
	// firstSampleWait is the interval between baseline and second samples for a newly observed card.
	firstSampleWait = 100 * time.Millisecond
	// minSampleInterval guards against unstable rate spikes on back-to-back polls.
	minSampleInterval = 50 * time.Millisecond
)

type monitoredCard struct {
	bdf string
	dev sysmanDevice
}

type counterValue struct {
	value     uint64
	timestamp uint64
	valid     bool
}

type counterSample struct {
	wall   time.Time
	active counterValue
	energy counterValue
}

type counterRates struct {
	hasUtil  bool
	util     float64
	hasPower bool
	power    float64
}

func (r counterRates) utilizationPercent() uint32 {
	if !r.hasUtil || r.util <= 0 {
		return 0
	}
	pct := math.Round(r.util * 100)
	if pct > 100 {
		return 100
	}
	return uint32(pct)
}

func (r counterRates) powerWatts() uint32 {
	if !r.hasPower || r.power <= 0 {
		return 0
	}
	return uint32(math.Round(r.power))
}

func readTemperature(dev sysmanDevice) uint32 {
	sensors, ret := dev.EnumTemperatureSensors()
	if !ret.IsSuccess() || len(sensors) == 0 {
		return 0
	}

	var (
		hasGPU   bool
		maxGPU   float64
		hasOther bool
		maxOther float64
	)
	for _, sensor := range sensors {
		temp, sRet := sensor.GetState()
		if !sRet.IsSuccess() || math.IsNaN(temp) || math.IsInf(temp, 0) {
			continue
		}
		props, pRet := sensor.GetProperties()
		isGPU := pRet.IsSuccess() && props.SensorType() == zes.ZES_TEMP_SENSORS_GPU
		if isGPU {
			if !hasGPU || temp > maxGPU {
				maxGPU = temp
				hasGPU = true
			}
		} else {
			if !hasOther || temp > maxOther {
				maxOther = temp
				hasOther = true
			}
		}
	}

	var chosen float64
	switch {
	case hasGPU:
		chosen = maxGPU
	case hasOther:
		chosen = maxOther
	default:
		return 0
	}
	if chosen <= 0 {
		return 0
	}
	return uint32(math.Round(chosen))
}

func readCounters(dev sysmanDevice, now time.Time) counterSample {
	sample := counterSample{wall: now}

	if engines, ret := dev.EnumEngineGroups(); ret.IsSuccess() {
		for _, eng := range engines {
			props, pRet := eng.GetProperties()
			if !pRet.IsSuccess() || props.Group() != zes.ZES_ENGINE_GROUP_ALL || props.IsOnSubdevice() {
				continue
			}
			if stats, aRet := eng.GetActivity(); aRet.IsSuccess() {
				sample.active = counterValue{
					value:     stats.ActiveTime,
					timestamp: stats.Timestamp,
					valid:     true,
				}
				break
			}
		}
	}

	if domains, ret := dev.EnumPowerDomains(); ret.IsSuccess() {
		for _, pwr := range domains {
			props, pRet := pwr.GetProperties()
			if !pRet.IsSuccess() || props.IsOnSubdevice() {
				continue
			}
			if energy, eRet := pwr.GetEnergyCounter(); eRet.IsSuccess() {
				sample.energy = counterValue{
					value:     energy.Energy,
					timestamp: energy.Timestamp,
					valid:     true,
				}
				break
			}
		}
	}

	return sample
}

func computeCounterRates(prev, cur counterSample, prevRates counterRates) counterRates {
	var rates counterRates

	if prev.active.valid && cur.active.valid {
		if cur.active.timestamp > prev.active.timestamp && cur.active.value >= prev.active.value {
			dActive := cur.active.value - prev.active.value
			dTS := cur.active.timestamp - prev.active.timestamp
			util := float64(dActive) / float64(dTS)
			if util > 1.0 {
				util = 1.0
			}
			rates.util = util
			rates.hasUtil = true
		} else if cur.active.timestamp == prev.active.timestamp && prevRates.hasUtil {
			rates.util = prevRates.util
			rates.hasUtil = true
		}
	}

	if prev.energy.valid && cur.energy.valid {
		if cur.energy.timestamp > prev.energy.timestamp && cur.energy.value >= prev.energy.value {
			dEnergy := cur.energy.value - prev.energy.value
			dTime := cur.energy.timestamp - prev.energy.timestamp
			rates.power = float64(dEnergy) / float64(dTime)
			rates.hasPower = true
		} else if cur.energy.timestamp == prev.energy.timestamp && prevRates.hasPower {
			rates.power = prevRates.power
			rates.hasPower = true
		}
	}

	return rates
}

func sampleIntervalTooShort(prev, cur counterSample) bool {
	if prev.wall.IsZero() || cur.wall.IsZero() {
		return false
	}
	dt := cur.wall.Sub(prev.wall)
	return dt >= 0 && dt < minSampleInterval
}

func (in *intel) sampleRates(cards []monitoredCard) map[string]counterRates {
	if len(cards) == 0 {
		in.rateMu.Lock()
		clear(in.samples)
		clear(in.rates)
		in.rateMu.Unlock()
		return nil
	}

	var first []monitoredCard
	firstSet := make(map[string]struct{})
	in.rateMu.Lock()
	for _, c := range cards {
		if _, ok := in.samples[c.bdf]; !ok {
			first = append(first, c)
			firstSet[c.bdf] = struct{}{}
		}
	}
	in.rateMu.Unlock()

	if len(first) > 0 {
		baselines := make(map[string]counterSample, len(first))
		for _, c := range first {
			baselines[c.bdf] = readCounters(c.dev, in.now())
		}
		in.rateMu.Lock()
		for bdf, s := range baselines {
			if _, ok := in.samples[bdf]; !ok {
				in.samples[bdf] = s
			}
		}
		in.rateMu.Unlock()

		// Sleep without holding rateMu so concurrent calls never block on first-sample waits.
		in.sleep(firstSampleWait)
	}

	current := make(map[string]counterSample, len(cards))
	for _, c := range cards {
		current[c.bdf] = readCounters(c.dev, in.now())
	}

	out := make(map[string]counterRates, len(cards))
	in.rateMu.Lock()
	defer in.rateMu.Unlock()
	for _, c := range cards {
		cur := current[c.bdf]
		prev, hasPrev := in.samples[c.bdf]
		_, isFirst := firstSet[c.bdf]
		if hasPrev && !isFirst && sampleIntervalTooShort(prev, cur) {
			out[c.bdf] = in.rates[c.bdf]
			continue
		}
		var rates counterRates
		if hasPrev {
			rates = computeCounterRates(prev, cur, in.rates[c.bdf])
		}
		in.rates[c.bdf] = rates
		in.samples[c.bdf] = cur
		out[c.bdf] = rates
	}
	for bdf := range in.samples {
		if _, ok := current[bdf]; !ok {
			delete(in.samples, bdf)
			delete(in.rates, bdf)
		}
	}
	return out
}
