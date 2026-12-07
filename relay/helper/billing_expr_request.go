package helper

import (
	"encoding/binary"
	"errors"
	"io"
	"maps"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
)

// ResolveIncomingBillingExprRequestInput freezes the request context a billing
// expression reads. Only expressions that call param() read the body; for the
// others it is not loaded, so a disk-cached body never moves into memory and
// the snapshot does not keep the whole request alive until settlement.
func ResolveIncomingBillingExprRequestInput(c *gin.Context, info *relaycommon.RelayInfo, readsBody bool) (billingexpr.RequestInput, error) {
	if info != nil && info.BillingRequestInput != nil {
		input := cloneRequestInput(*info.BillingRequestInput)
		merged := cloneStringMap(info.RequestHeaders)
		maps.Copy(merged, input.Headers)
		input.Headers = merged
		// A later expression, such as compact repricing, may read a body the
		// first expression did not need.
		if readsBody && input.Body == nil {
			bodyBytes, err := readIncomingBillingExprBody(c)
			if err != nil {
				return billingexpr.RequestInput{}, err
			}
			input.Body = bodyBytes
		}
		return input, nil
	}

	input := billingexpr.RequestInput{}
	if info != nil {
		input.Headers = cloneStringMap(info.RequestHeaders)
	}
	if !readsBody {
		return input, nil
	}

	bodyBytes, err := readIncomingBillingExprBody(c)
	if err != nil {
		return billingexpr.RequestInput{}, err
	}
	input.Body = bodyBytes
	return input, nil
}

// ResolveImageBillingRequestInput freezes only the validated scalar image
// parameters needed by pricing. Image files, prompts and base64 payloads are
// deliberately excluded, including for multipart edits.
func ResolveImageBillingRequestInput(c *gin.Context, info *relaycommon.RelayInfo, input billingexpr.RequestInput) (billingexpr.RequestInput, error) {
	request, ok := info.Request.(*dto.ImageRequest)
	if !ok {
		return input, nil
	}
	count, err := request.ImageCount(false)
	if err != nil {
		return input, err
	}
	body := map[string]any{"model": request.Model, "n": count, "size": request.Size, "quality": request.Quality}
	if request.BillingParameters != nil {
		body["parameters"] = request.BillingParameters
	}
	encoded, err := common.Marshal(body)
	if err != nil {
		return input, err
	}
	input.Body = encoded
	input.ImageCount = &count
	return input, nil
}

func BuildBillingExprRequestInputFromRequest(request dto.Request, headers map[string]string) (billingexpr.RequestInput, error) {
	input := billingexpr.RequestInput{
		Headers: cloneStringMap(headers),
	}
	if request == nil {
		return input, nil
	}

	bodyBytes, err := common.Marshal(request)
	if err != nil {
		return billingexpr.RequestInput{}, err
	}
	input.Body = bodyBytes
	return input, nil
}

func readIncomingBillingExprBody(c *gin.Context) ([]byte, error) {
	if c == nil || c.Request == nil || !isJSONContentType(c.Request.Header.Get("Content-Type")) {
		return nil, nil
	}
	storage, err := common.GetBodyStorage(c)
	if err != nil {
		return nil, err
	}
	return storage.Bytes()
}

func cloneRequestInput(src billingexpr.RequestInput) billingexpr.RequestInput {
	input := billingexpr.RequestInput{
		Headers: cloneStringMap(src.Headers),
	}
	if src.ImageCount != nil {
		count := *src.ImageCount
		input.ImageCount = &count
	}
	if len(src.Body) > 0 {
		input.Body = append([]byte(nil), src.Body...)
	}
	return input
}

func isJSONContentType(contentType string) bool {
	contentType = strings.ToLower(strings.TrimSpace(contentType))
	return strings.HasPrefix(contentType, "application/json")
}

func cloneStringMap(src map[string]string) map[string]string {
	if len(src) == 0 {
		return map[string]string{}
	}
	dst := make(map[string]string, len(src))
	for key, value := range src {
		if strings.TrimSpace(key) == "" {
			continue
		}
		dst[key] = value
	}
	return dst
}

// PCMAudioSeconds uses complete PCM frames, not a duration declared by the caller.
// Unrecognised containers, ambiguous timelines and truncated chunks are rejected.
func PCMAudioSeconds(r io.ReadSeeker, size int64) (float64, error) {
	bad := errors.New("exact duration requires a valid uncompressed PCM WAV file")
	var h [16]byte
	le := binary.LittleEndian
	if size < 44 {
		return 0, bad
	}
	if _, err := io.ReadFull(r, h[:12]); err != nil || string(h[:4]) != "RIFF" || string(h[8:12]) != "WAVE" || int64(le.Uint32(h[4:8]))+8 != size {
		return 0, bad
	}
	var rate, align, nbytes int64
	for pos := int64(12); pos < size; {
		if _, err := io.ReadFull(r, h[:8]); err != nil {
			return 0, bad
		}
		id, n := string(h[:4]), int64(le.Uint32(h[4:8]))
		pos += 8 + n + (n % 2)
		if pos > size {
			return 0, bad
		}
		switch id {
		case "fmt ":
			if rate != 0 || n != 16 {
				return 0, bad
			}
			if _, err := io.ReadFull(r, h[:]); err != nil {
				return 0, bad
			}
			ch, bits := int64(le.Uint16(h[2:])), int64(le.Uint16(h[14:]))
			rate, align = int64(le.Uint32(h[4:])), int64(le.Uint16(h[12:]))
			if le.Uint16(h[:]) != 1 || ch < 1 || ch > 8 || rate < 8000 || rate > 192000 || (bits != 8 && bits != 16 && bits != 24 && bits != 32) || align != ch*bits/8 || int64(le.Uint32(h[8:])) != rate*align {
				return 0, bad
			}
		case "data":
			if align == 0 || n == 0 || nbytes != 0 || n%align != 0 {
				return 0, bad
			}
			nbytes = n
		case "LIST":
			if n < 4 {
				return 0, bad
			}
			if _, err := io.ReadFull(r, h[:4]); err != nil || string(h[:4]) != "INFO" {
				return 0, bad
			}
		case "JUNK", "bext":
		default:
			return 0, bad
		}
		if _, err := r.Seek(pos, io.SeekStart); err != nil {
			return 0, bad
		}
	}
	if nbytes == 0 {
		return 0, bad
	}
	sec := float64(nbytes/align) / float64(rate)
	if sec > billingexpr.MaxInputAudioSeconds {
		return 0, bad
	}
	return sec, nil
}
