package providers

import "github.com/AltairaLabs/PromptKit/runtime/v2/logger"

// SampledParam is one sampling parameter as a request sends it: Send reports
// whether it goes on the wire at all, and Value is what is sent. A parameter
// that is not sent has Value 0.
type SampledParam struct {
	Value float32
	Send  bool
}

// Ptr returns a pointer to Value when the parameter is sent, else nil, for a
// wire struct whose field is a pointer with omitempty.
func (p SampledParam) Ptr() *float32 {
	if !p.Send {
		return nil
	}
	v := p.Value
	return &v
}

// Sampling is the temperature and top_p one request sends.
type Sampling struct {
	Temperature SampledParam
	TopP        SampledParam
}

// SamplingRules is what one API accepts, for ResolveSampling.
type SamplingRules struct {
	// ProviderID names the provider in the warning logged, once per provider
	// and parameter, for a parameter that is set but not sent.
	ProviderID string
	// Supported reports whether the API takes param (ParamTemperature or
	// ParamTopP) for this model: BaseProvider.ParamSupported, or the
	// provider's own unsupported_params check. Nil takes both.
	Supported func(param string) bool
	// TopPZeroInvalid is true for an API that rejects a top_p of 0 (it
	// requires top_p > 0, as OpenAI and vLLM do). An explicit 0 is then not
	// sent, and the API's own default applies.
	TopPZeroInvalid bool
	// TemperatureOrTopP is true for an API that rejects temperature and
	// top_p together (Claude 4 and later models). When both are set, top_p
	// is not sent.
	TemperatureOrTopP bool
}

// ResolveSampling decides the temperature and top_p a request sends, the one
// rule every provider applies:
//
//   - A parameter the request sets wins over the provider default. The
//     request sets it with its Set flag (TemperatureSet, TopPSet) or any
//     non-zero value.
//   - Otherwise the provider default applies when it is set, the same way
//     (ProviderDefaults.TemperatureSet, TopPSet, or a non-zero value).
//   - A parameter neither sets is not sent, so the API's own default applies.
//     An explicit 0 is sent as 0.
//   - A set parameter the API does not take (rules.Supported), whose value
//     it rejects (a top_p of 0 under rules.TopPZeroInvalid), or that it
//     rejects alongside the other (top_p with a temperature, under
//     rules.TemperatureOrTopP) is not sent, with a warning.
func ResolveSampling(req *PredictionRequest, defaults ProviderDefaults, rules SamplingRules) Sampling {
	temperature := pickSampled(
		req.Temperature, req.TemperatureSet || req.Temperature != 0,
		defaults.Temperature, defaults.TemperatureSet || defaults.Temperature != 0)
	topP := pickSampled(
		req.TopP, req.TopPSet || req.TopP != 0,
		defaults.TopP, defaults.TopPSet || defaults.TopP != 0)

	temperature = rules.admit(ParamTemperature, temperature, false)
	topP = rules.admit(ParamTopP, topP, rules.TopPZeroInvalid)
	if rules.TemperatureOrTopP && temperature.Send && topP.Send {
		warnUnsentOnce(rules.ProviderID, ParamTopP,
			"a prompt parameter is not sent: the provider's API does not take top_p together with temperature")
		topP = SampledParam{}
	}
	return Sampling{Temperature: temperature, TopP: topP}
}

// pickSampled returns the request's value when it is set, else the default's
// when that is set, else a parameter that is not sent.
func pickSampled(reqValue float32, reqSet bool, defValue float32, defSet bool) SampledParam {
	switch {
	case reqSet:
		return SampledParam{Value: reqValue, Send: true}
	case defSet:
		return SampledParam{Value: defValue, Send: true}
	default:
		return SampledParam{}
	}
}

// admit withholds a set parameter the API does not take, or a zero it
// rejects, warning once that it is not sent.
func (r SamplingRules) admit(param string, p SampledParam, zeroInvalid bool) SampledParam {
	if !p.Send {
		return p
	}
	switch {
	case r.Supported != nil && !r.Supported(param):
		warnUnsentOnce(r.ProviderID, param, "a prompt parameter is not sent: the provider's API does not take it")
	case zeroInvalid && p.Value == 0:
		warnUnsentOnce(r.ProviderID, param, "a prompt parameter is not sent: the provider's API rejects a value of 0")
	default:
		return p
	}
	return SampledParam{}
}

// warnUnsentOnce logs msg once per provider and parameter.
func warnUnsentOnce(providerID, param, msg string) {
	if _, loaded := unsentParamOnce.LoadOrStore(providerID+"|"+param, struct{}{}); loaded {
		return
	}
	logger.Warn(msg, "provider", providerID, "param", param)
}
