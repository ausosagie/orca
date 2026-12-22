package api

import (
	"encoding/json"
	"errors"
	"fmt"
)

// These are the fields in Gemini's format that can't make a request cost more
// than its length and output limit suggest. Others are refused, as in
// paidFields. Google also accepts names such as max_output_tokens, which are
// refused so that each setting has only one name. sessionField is an exception: it
// is accepted here, and removed before the request is forwarded.
var (
	geminiFields = map[string]bool{
		"contents": true, "generationConfig": true, "safetySettings": true, sessionField: true, "systemInstruction": true,
		"toolConfig": true, "tools": true,
	}
	geminiConfigFields = map[string]bool{
		"candidateCount": true, "frequencyPenalty": true, "logprobs": true, "maxOutputTokens": true,
		"mediaResolution": true, "presencePenalty": true, "responseJsonSchema": true, "responseLogprobs": true,
		"responseMimeType": true, "responseModalities": true, "responseSchema": true, "seed": true,
		"stopSequences": true, "temperature": true, "thinkingConfig": true, "topK": true, "topP": true,
	}
	geminiToolFields       = map[string]bool{"functionDeclarations": true} // run by the app
	geminiToolConfigFields = map[string]bool{"functionCallingConfig": true}
	geminiContentFields    = map[string]bool{"parts": true, "role": true}
	geminiPartFields       = map[string]bool{
		"functionCall": true, "functionResponse": true, "inlineData": true, "text": true, "thought": true,
		"thoughtSignature": true,
	}
	geminiResultFields = map[string]bool{
		"id": true, "name": true, "parts": true, "response": true, "scheduling": true, "willContinue": true,
	}
	// geminiImages leaves out GIF, because each frame could count as an image.
	geminiImages = map[string]bool{
		"image/heic": true, "image/heif": true, "image/jpeg": true, "image/png": true, "image/webp": true,
	}
	geminiDataFields = map[string]bool{"data": true, "displayName": true, "mimeType": true}
)

// sessionField is sent by the Antigravity SDK. Google doesn't document it for this
// API, so it could add to the cost, and Orca removes it.
const sessionField = "sessionId"

// withoutSession returns a request in Gemini's format without its sessionField.
// Other requests stay exactly as they are.
func withoutSession(body []byte) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	if _, ok := fields[sessionField]; !ok {
		return body, nil
	}
	delete(fields, sessionField)
	return encodeFields(fields)
}

// checkGeminiRequest does the same as checkPaidRequest for Gemini's format. The
// output limit must be set, and covers reasoning too.
func checkGeminiRequest(body []byte) (paidSize, error) {
	request, err := decodePaidRequest(body)
	if err != nil {
		return paidSize{}, err
	}
	if err := checkFields("request", request, geminiFields); err != nil {
		return paidSize{}, err
	}
	output, err := checkGeminiConfig(request["generationConfig"])
	if err != nil {
		return paidSize{}, err
	}
	if err := checkFields("toolConfig", request["toolConfig"], geminiToolConfigFields); err != nil {
		return paidSize{}, err
	}
	tools, err := listOf("tools", request["tools"])
	if err != nil {
		return paidSize{}, err
	}
	for _, tool := range tools {
		if err := checkFields("tools", tool, geminiToolFields); err != nil {
			return paidSize{}, err
		}
	}
	contents, err := listOf("contents", request["contents"])
	if err != nil {
		return paidSize{}, err
	}
	var found images
	for _, content := range append(contents, request["systemInstruction"]) {
		if err := checkFields("contents", content, geminiContentFields); err != nil {
			return paidSize{}, err
		}
		more, err := findGeminiImages(field(content, "parts"), geminiPartFields)
		if err != nil {
			return paidSize{}, err
		}
		found.add(more)
	}
	return paidSize{input: inputLimit(body, found), output: output}, nil
}

// checkGeminiConfig returns the output limit in a generationConfig. It returns an
// error if there is none, or if another setting adds to the cost.
func checkGeminiConfig(config any) (maxOutput int, err error) {
	if err := checkFields("generationConfig", config, geminiConfigFields); err != nil {
		return 0, err
	}
	if count := field(config, "candidateCount"); count != nil {
		if n, err := highestLimit(1, count); err != nil || n != 1 {
			return 0, errors.New("generationConfig: only one candidate is available in requests that Orca pays for")
		}
	}
	kinds, err := listOf("responseModalities", field(config, "responseModalities"))
	if err != nil {
		return 0, err
	}
	for _, kind := range kinds {
		if kind != "TEXT" {
			return 0, errors.New("responseModalities: only TEXT is available in requests that Orca pays for")
		}
	}
	maxOutput, err = highestLimit(1, field(config, "maxOutputTokens"))
	if err != nil {
		return 0, err
	}
	if maxOutput == 0 {
		return 0, errors.New("generationConfig: maxOutputTokens is missing")
	}
	return maxOutput, nil
}

// findGeminiImages returns the images in a list of parts, which may only have
// the allowed fields. It returns an error if there is another kind of file, as
// in findImages.
func findGeminiImages(value any, allowed map[string]bool) (images, error) {
	parts, err := listOf("parts", value)
	if err != nil {
		return images{}, err
	}
	var found images
	for _, part := range parts {
		if err := checkFields("parts", part, allowed); err != nil {
			return images{}, err
		}
		if data := field(part, "inlineData"); data != nil {
			if err := checkFields("inlineData", data, geminiDataFields); err != nil {
				return images{}, err
			}
			kind, _ := field(data, "mimeType").(string)
			if !geminiImages[kind] {
				return images{}, fmt.Errorf("a file of type %q is not available in requests that Orca pays for, only text and common images are", kind)
			}
			content, _ := field(data, "data").(string)
			found.add(images{count: 1, bytes: len(content)})
		}
		if result := field(part, "functionResponse"); result != nil {
			if err := checkFields("functionResponse", result, geminiResultFields); err != nil {
				return images{}, err
			}
			// The files of a tool's result can't have results of their own.
			more, err := findGeminiImages(field(result, "parts"), map[string]bool{"inlineData": true})
			if err != nil {
				return images{}, err
			}
			found.add(more)
		}
	}
	return found, nil
}

// listOf returns value as a list, which is empty if value is nil. The error names
// the field that value came from.
func listOf(name string, value any) ([]any, error) {
	if value == nil {
		return nil, nil
	}
	list, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("%s is not a list", name)
	}
	return list, nil
}
