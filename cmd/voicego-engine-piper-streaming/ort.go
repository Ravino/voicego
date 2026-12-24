//go:build piper_streaming_real

package main

/*
#cgo CFLAGS: -I${SRCDIR}/third_party/onnxruntime
#cgo LDFLAGS: -lonnxruntime

#include <onnxruntime_c_api.h>
#include <pthread.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

typedef struct {
    const OrtApi* api;
    OrtEnv* env;
    OrtSession* session;
    size_t n_inputs;
    size_t n_outputs;
    char* input_names[8];
    char* output_names[8];
    int input_type[8];
    int output_type[8];
    int64_t input_rank[8];
    int64_t output_rank[8];
    int64_t input_dims[8][8];
    int64_t output_dims[8][8];
} VgSession;

typedef struct {
    const OrtApi* api;
    OrtValue* value;
    float* data;
    size_t total;
    int64_t rank;
    int64_t dims[8];
} VgTensor;

static pthread_mutex_t vg_env_mu = PTHREAD_MUTEX_INITIALIZER;
static pthread_mutex_t vg_api_mu = PTHREAD_MUTEX_INITIALIZER;
static OrtEnv* vg_env = NULL;
static const OrtApi* vg_api_cache = NULL;

static const OrtApi* vg_get_api(char* err, size_t errsz) {
    pthread_mutex_lock(&vg_api_mu);
    const OrtApi* api = vg_api_cache;
    if (api != NULL) {
        pthread_mutex_unlock(&vg_api_mu);
        return api;
    }
    const OrtApiBase* base = OrtGetApiBase();
    if (!base || !base->GetApi) {
        pthread_mutex_unlock(&vg_api_mu);
        snprintf(err, errsz, "OrtGetApiBase returned null");
        return NULL;
    }
    api = base->GetApi(ORT_API_VERSION);
    if (!api) {
        pthread_mutex_unlock(&vg_api_mu);
        snprintf(err, errsz, "OrtApi version %d unavailable", ORT_API_VERSION);
        return NULL;
    }
    vg_api_cache = api;
    pthread_mutex_unlock(&vg_api_mu);
    return api;
}

static int vg_status_fail(const OrtApi* api, OrtStatus* st, char* err, size_t errsz) {
    if (st) {
        const char* msg = api->GetErrorMessage(st);
        snprintf(err, errsz, "%s", msg ? msg : "onnxruntime error");
        api->ReleaseStatus(st);
    } else if (errsz > 0 && err[0] == '\0') {
        snprintf(err, errsz, "onnxruntime error");
    }
    return -1;
}

static int vg_ensure_env(const OrtApi* api, char* err, size_t errsz) {
    pthread_mutex_lock(&vg_env_mu);
    if (vg_env != NULL) {
        pthread_mutex_unlock(&vg_env_mu);
        return 0;
    }
    OrtStatus* st = api->CreateEnv(ORT_LOGGING_LEVEL_WARNING, "piper-streaming", &vg_env);
    if (st) {
        vg_env = NULL;
        vg_status_fail(api, st, err, errsz);
        pthread_mutex_unlock(&vg_env_mu);
        return -1;
    }
    pthread_mutex_unlock(&vg_env_mu);
    return 0;
}

const char* vg_ort_version(void) {
    const OrtApiBase* base = OrtGetApiBase();
    if (!base || !base->GetVersionString) return "onnxruntime unavailable";
    const char* v = base->GetVersionString();
    return v ? v : "unknown";
}

static int vg_fill_meta(const OrtApi* api, VgSession* s, int is_output, char* err, size_t errsz) {
    OrtAllocator* alloc = NULL;
    OrtStatus* st = api->GetAllocatorWithDefaultOptions(&alloc);
    if (st) return vg_status_fail(api, st, err, errsz);
    size_t count = 0;
    if (is_output) st = api->SessionGetOutputCount(s->session, &count);
    else st = api->SessionGetInputCount(s->session, &count);
    if (st) return vg_status_fail(api, st, err, errsz);
    if (count > 8) {
        snprintf(err, errsz, "model has too many %s (%zu > 8)", is_output ? "outputs" : "inputs", count);
        return -1;
    }
    if (is_output) s->n_outputs = count; else s->n_inputs = count;
    for (size_t i = 0; i < count; i++) {
        char* name = NULL;
        if (is_output) st = api->SessionGetOutputName(s->session, i, alloc, &name);
        else st = api->SessionGetInputName(s->session, i, alloc, &name);
        if (st) return vg_status_fail(api, st, err, errsz);
        char* dup = name ? strdup(name) : strdup("");
        if (name) {
            OrtStatus* fst = api->AllocatorFree(alloc, name);
            if (fst) fst = (api->ReleaseStatus(fst), (OrtStatus*)NULL);
        }
        if (!dup) { snprintf(err, errsz, "out of memory copying tensor name"); return -1; }
        if (is_output) s->output_names[i] = dup; else s->input_names[i] = dup;

        OrtTypeInfo* ti = NULL;
        if (is_output) st = api->SessionGetOutputTypeInfo(s->session, i, &ti);
        else st = api->SessionGetInputTypeInfo(s->session, i, &ti);
        if (st) return vg_status_fail(api, st, err, errsz);
        const OrtTensorTypeAndShapeInfo* tsi = NULL;
        st = api->CastTypeInfoToTensorInfo(ti, &tsi);
        if (st) { api->ReleaseTypeInfo(ti); return vg_status_fail(api, st, err, errsz); }
        if (!tsi) { api->ReleaseTypeInfo(ti); snprintf(err, errsz, "tensor %zu is not a tensor type", i); return -1; }
        ONNXTensorElementDataType dt;
        st = api->GetTensorElementType(tsi, &dt);
        if (st) { api->ReleaseTypeInfo(ti); return vg_status_fail(api, st, err, errsz); }
        size_t rank = 0;
        st = api->GetDimensionsCount(tsi, &rank);
        if (st) { api->ReleaseTypeInfo(ti); return vg_status_fail(api, st, err, errsz); }
        if (rank > 8) { api->ReleaseTypeInfo(ti); snprintf(err, errsz, "tensor %zu rank %zu > 8", i, rank); return -1; }
        int64_t dims[8] = {0};
        if (rank > 0) {
            st = api->GetDimensions(tsi, dims, rank);
            if (st) { api->ReleaseTypeInfo(ti); return vg_status_fail(api, st, err, errsz); }
        }
        api->ReleaseTypeInfo(ti);
        if (is_output) {
            s->output_type[i] = (int)dt;
            s->output_rank[i] = (int64_t)rank;
            for (size_t d = 0; d < rank; d++) s->output_dims[i][d] = dims[d];
        } else {
            s->input_type[i] = (int)dt;
            s->input_rank[i] = (int64_t)rank;
            for (size_t d = 0; d < rank; d++) s->input_dims[i][d] = dims[d];
        }
    }
    return 0;
}

static void vg_session_destroy(VgSession* s) {
    if (!s) return;
    if (s->api) {
        if (s->session) s->api->ReleaseSession(s->session);
        // Names were allocated with strdup; release with free.
    }
    for (size_t i = 0; i < 8; i++) {
        free(s->input_names[i]);
        free(s->output_names[i]);
    }
    free(s);
}

int vg_session_open(const char* model_path, int intra_threads, VgSession** out, char* err, size_t errsz) {
    if (errsz) err[0] = '\0';
    const OrtApi* api = vg_get_api(err, errsz);
    if (!api) return -1;
    if (vg_ensure_env(api, err, errsz) != 0) return -1;

    OrtSessionOptions* opts = NULL;
    OrtStatus* st = api->CreateSessionOptions(&opts);
    if (st) return vg_status_fail(api, st, err, errsz);
    if (intra_threads < 1) intra_threads = 1;
    if ((st = api->SetIntraOpNumThreads(opts, intra_threads)) ||
        (st = api->SetInterOpNumThreads(opts, 1)) ||
        (st = api->SetSessionGraphOptimizationLevel(opts, ORT_ENABLE_ALL)) ||
        (st = api->SetSessionLogSeverityLevel(opts, 3))) {
        api->ReleaseSessionOptions(opts);
        return vg_status_fail(api, st, err, errsz);
    }
    OrtSession* sess = NULL;
    st = api->CreateSession(vg_env, model_path, opts, &sess);
    api->ReleaseSessionOptions(opts);
    if (st) return vg_status_fail(api, st, err, errsz);

    VgSession* s = (VgSession*)calloc(1, sizeof(VgSession));
    if (!s) { api->ReleaseSession(sess); snprintf(err, errsz, "out of memory"); return -1; }
    s->api = api;
    s->session = sess;
    if (vg_fill_meta(api, s, 0, err, errsz) != 0 || vg_fill_meta(api, s, 1, err, errsz) != 0) {
        vg_session_destroy(s);
        return -1;
    }
    *out = s;
    return 0;
}

void vg_session_close(VgSession* s) { vg_session_destroy(s); }

int vg_session_input_count(VgSession* s) { return (int)s->n_inputs; }
int vg_session_output_count(VgSession* s) { return (int)s->n_outputs; }

int vg_session_meta(VgSession* s, int is_output, int idx, char* name, size_t name_sz,
                    int* dtype, int* rank, int64_t* dims, int max_dims, char* err, size_t errsz) {
    if (errsz) err[0] = '\0';
    size_t n = is_output ? s->n_outputs : s->n_inputs;
    if (idx < 0 || (size_t)idx >= n) { snprintf(err, errsz, "tensor index out of range"); return -1; }
    const char* nm = is_output ? s->output_names[idx] : s->input_names[idx];
    if (!nm) nm = "";
    if (name_sz) snprintf(name, name_sz, "%s", nm);
    *dtype = is_output ? s->output_type[idx] : s->input_type[idx];
    int64_t r = is_output ? s->output_rank[idx] : s->input_rank[idx];
    if (r > max_dims) { snprintf(err, errsz, "tensor rank %lld exceeds caller cap %d", (long long)r, max_dims); return -1; }
    *rank = (int)r;
    for (int i = 0; i < r; i++) dims[i] = is_output ? s->output_dims[idx][i] : s->input_dims[idx][i];
    return 0;
}

static int vg_inspect_output(const OrtApi* api, OrtValue* val, VgTensor* out, char* err, size_t errsz) {
    OrtTensorTypeAndShapeInfo* tsi = NULL;
    OrtStatus* st = api->GetTensorTypeAndShape(val, &tsi);
    if (st) return vg_status_fail(api, st, err, errsz);
    ONNXTensorElementDataType dt;
    st = api->GetTensorElementType(tsi, &dt);
    if (st) { api->ReleaseTensorTypeAndShapeInfo(tsi); return vg_status_fail(api, st, err, errsz); }
    if (dt != ONNX_TENSOR_ELEMENT_DATA_TYPE_FLOAT) {
        api->ReleaseTensorTypeAndShapeInfo(tsi);
        snprintf(err, errsz, "output tensor is not float32 (dtype=%d)", (int)dt);
        return -1;
    }
    size_t rank = 0;
    st = api->GetDimensionsCount(tsi, &rank);
    if (st) { api->ReleaseTensorTypeAndShapeInfo(tsi); return vg_status_fail(api, st, err, errsz); }
    if (rank > 8) {
        api->ReleaseTensorTypeAndShapeInfo(tsi);
        snprintf(err, errsz, "output rank %zu > 8", rank);
        return -1;
    }
    int64_t dims[8] = {0};
    if (rank > 0) {
        st = api->GetDimensions(tsi, dims, rank);
        if (st) { api->ReleaseTensorTypeAndShapeInfo(tsi); return vg_status_fail(api, st, err, errsz); }
    }
    size_t total = 0;
    st = api->GetTensorShapeElementCount(tsi, &total);
    api->ReleaseTensorTypeAndShapeInfo(tsi);
    if (st) return vg_status_fail(api, st, err, errsz);
    void* data = NULL;
    st = api->GetTensorMutableData(val, &data);
    if (st) return vg_status_fail(api, st, err, errsz);
    out->api = api;
    out->value = val;
    out->data = (float*)data;
    out->total = total;
    out->rank = (int64_t)rank;
    for (size_t i = 0; i < rank; i++) out->dims[i] = dims[i];
    return 0;
}

void vg_tensor_free(VgTensor* t) {
    if (t && t->api && t->value) t->api->ReleaseValue(t->value);
    if (t) {
        t->api = NULL;
        t->value = NULL;
        t->data = NULL;
        t->total = 0;
        t->rank = 0;
    }
}

int vg_run_encoder(VgSession* s, const int64_t* ids, int64_t n_ids, const float* scales,
                   VgTensor* out, char* err, size_t errsz) {
    if (errsz) err[0] = '\0';
    if (!s || !s->session || !ids || n_ids <= 0 || !scales) {
        snprintf(err, errsz, "invalid encoder arguments");
        return -1;
    }
    const OrtApi* api = s->api;
    OrtMemoryInfo* mi = NULL;
    OrtStatus* st = api->CreateCpuMemoryInfo(OrtArenaAllocator, OrtMemTypeDefault, &mi);
    if (st) return vg_status_fail(api, st, err, errsz);
    OrtValue *v_ids = NULL, *v_len = NULL, *v_scales = NULL, *v_out = NULL;
    int rc = -1;
    int64_t shape_ids[2] = {1, n_ids};
    int64_t len_val = n_ids;
    int64_t shape_len[1] = {1};
    int64_t shape_scales[1] = {3};

    if ((st = api->CreateTensorWithDataAsOrtValue(mi, (void*)ids, (size_t)n_ids * sizeof(int64_t),
            shape_ids, 2, ONNX_TENSOR_ELEMENT_DATA_TYPE_INT64, &v_ids))) goto done;
    if ((st = api->CreateTensorWithDataAsOrtValue(mi, &len_val, sizeof(int64_t),
            shape_len, 1, ONNX_TENSOR_ELEMENT_DATA_TYPE_INT64, &v_len))) goto done;
    if ((st = api->CreateTensorWithDataAsOrtValue(mi, (void*)scales, 3 * sizeof(float),
            shape_scales, 1, ONNX_TENSOR_ELEMENT_DATA_TYPE_FLOAT, &v_scales))) goto done;

    const char* in_names[3] = {"input", "input_lengths", "scales"};
    const OrtValue* inputs[3] = {v_ids, v_len, v_scales};
    const char* out_names[1] = {"z"};
    st = api->Run(s->session, NULL, in_names, inputs, 3, out_names, 1, &v_out);
    if (st) goto done;
    if (!v_out) { snprintf(err, errsz, "encoder returned null z"); goto done; }
    if (vg_inspect_output(api, v_out, out, err, errsz) != 0) {
        // vg_inspect_output does not release val on failure
        api->ReleaseValue(v_out);
        v_out = NULL;
        goto done;
    }
    v_out = NULL; // ownership moved to out
    rc = 0;

done:
    if (v_ids) api->ReleaseValue(v_ids);
    if (v_len) api->ReleaseValue(v_len);
    if (v_scales) api->ReleaseValue(v_scales);
    if (v_out) api->ReleaseValue(v_out);
    api->ReleaseMemoryInfo(mi);
    if (rc != 0 && st) return vg_status_fail(api, st, err, errsz);
    return rc;
}

int vg_run_decoder(VgSession* s, const float* z, int64_t channels, int64_t frames,
                   VgTensor* out, char* err, size_t errsz) {
    if (errsz) err[0] = '\0';
    if (channels <= 0 || frames <= 0) { snprintf(err, errsz, "invalid decoder input shape"); return -1; }
    const OrtApi* api = s->api;
    OrtMemoryInfo* mi = NULL;
    OrtStatus* st = api->CreateCpuMemoryInfo(OrtArenaAllocator, OrtMemTypeDefault, &mi);
    if (st) return vg_status_fail(api, st, err, errsz);
    OrtValue* v_z = NULL;
    OrtValue* v_out = NULL;
    int rc = -1;
    int64_t shape[3] = {1, channels, frames};
    size_t bytes = (size_t)channels * (size_t)frames * sizeof(float);

    if ((st = api->CreateTensorWithDataAsOrtValue(mi, (void*)z, bytes,
            shape, 3, ONNX_TENSOR_ELEMENT_DATA_TYPE_FLOAT, &v_z))) goto done;
    const char* in_names[1] = {"z"};
    const OrtValue* inputs[1] = {v_z};
    const char* out_names[1] = {s->output_names[0] ? s->output_names[0] : "output"};
    st = api->Run(s->session, NULL, in_names, inputs, 1, out_names, 1, &v_out);
    if (st) goto done;
    if (!v_out) { snprintf(err, errsz, "decoder returned null output"); goto done; }
    if (vg_inspect_output(api, v_out, out, err, errsz) != 0) {
        api->ReleaseValue(v_out);
        v_out = NULL;
        goto done;
    }
    v_out = NULL;
    rc = 0;

done:
    if (v_z) api->ReleaseValue(v_z);
    if (v_out) api->ReleaseValue(v_out);
    api->ReleaseMemoryInfo(mi);
    if (rc != 0 && st) return vg_status_fail(api, st, err, errsz);
    return rc;
}
*/
import "C"

import (
	"fmt"
	"unsafe"
)

const (
	ortTensorInt64 = int(C.ONNX_TENSOR_ELEMENT_DATA_TYPE_INT64)
	ortTensorFloat = int(C.ONNX_TENSOR_ELEMENT_DATA_TYPE_FLOAT)
	ortMaxRank     = 8
)

type ortTensorMeta struct {
	Name  string
	DType int
	Rank  int
	Dims  []int64
}

type ortSession struct {
	ptr *C.VgSession
}

func ortVersion() string {
	return C.GoString(C.vg_ort_version())
}

func ortOpenSession(path string, intraThreads int) (*ortSession, error) {
	if intraThreads < 1 {
		intraThreads = 1
	}
	cpath := C.CString(path)
	defer C.free(unsafe.Pointer(cpath))
	errbuf := make([]byte, 1024)
	var s *C.VgSession
	rc := C.vg_session_open(cpath, C.int(intraThreads), &s, (*C.char)(unsafe.Pointer(&errbuf[0])), C.size_t(len(errbuf)))
	if rc != 0 {
		return nil, fmt.Errorf("%w: create ORT session %q: %s", ErrModelLoad, path, cStringBuf(errbuf))
	}
	if s == nil {
		return nil, fmt.Errorf("%w: create ORT session %q: null session", ErrModelLoad, path)
	}
	return &ortSession{ptr: s}, nil
}

func (s *ortSession) close() {
	if s != nil && s.ptr != nil {
		C.vg_session_close(s.ptr)
		s.ptr = nil
	}
}

func (s *ortSession) inputCount() int  { return int(C.vg_session_input_count(s.ptr)) }
func (s *ortSession) outputCount() int { return int(C.vg_session_output_count(s.ptr)) }

func (s *ortSession) meta(isOutput bool, idx int) (ortTensorMeta, error) {
	errbuf := make([]byte, 512)
	namebuf := make([]byte, 256)
	var dtype, rank C.int
	dims := make([]C.int64_t, ortMaxRank)
	flag := C.int(0)
	if isOutput {
		flag = 1
	}
	rc := C.vg_session_meta(s.ptr, flag, C.int(idx), (*C.char)(unsafe.Pointer(&namebuf[0])), C.size_t(len(namebuf)),
		&dtype, &rank, &dims[0], C.int(ortMaxRank),
		(*C.char)(unsafe.Pointer(&errbuf[0])), C.size_t(len(errbuf)))
	if rc != 0 {
		return ortTensorMeta{}, fmt.Errorf("%w: session metadata: %s", ErrModelLoad, cStringBuf(errbuf))
	}
	m := ortTensorMeta{Name: cStringBuf(namebuf), DType: int(dtype), Rank: int(rank)}
	for i := 0; i < m.Rank; i++ {
		m.Dims = append(m.Dims, int64(dims[i]))
	}
	return m, nil
}

type ortTensor struct {
	api *C.OrtApi
	val C.VgTensor
}

func (t *ortTensor) free() {
	if t != nil && t.val.value != nil {
		C.vg_tensor_free(&t.val)
	}
}

func (t *ortTensor) total() int { return int(t.val.total) }
func (t *ortTensor) rank() int  { return int(t.val.rank) }
func (t *ortTensor) dim(i int) int64 {
	return int64(t.val.dims[i])
}
func (t *ortTensor) dims() []int64 {
	n := int(t.val.rank)
	out := make([]int64, n)
	for i := 0; i < n; i++ {
		out[i] = int64(t.val.dims[i])
	}
	return out
}
func (t *ortTensor) dataPtr() unsafe.Pointer { return unsafe.Pointer(t.val.data) }

// copyOut copies n float32 values starting at offset in the ORT-owned buffer.
func (t *ortTensor) copyOut(offset, n int) []float32 {
	out := make([]float32, n)
	if n == 0 {
		return out
	}
	src := unsafe.Slice((*float32)(unsafe.Pointer(t.val.data)), int(t.val.total))
	copy(out, src[offset:offset+n])
	return out
}

func (s *ortSession) runEncoder(ids []int64, scales [3]float32) (*ortTensor, error) {
	if len(ids) == 0 {
		return nil, fmt.Errorf("%w: empty phoneme sequence", ErrSynth)
	}
	idsBuf := C.malloc(C.size_t(len(ids) * 8))
	if idsBuf == nil {
		return nil, fmt.Errorf("%w: allocate phoneme input", ErrSynth)
	}
	defer C.free(idsBuf)
	dst := unsafe.Slice((*int64)(idsBuf), len(ids))
	copy(dst, ids)

	scalesBuf := C.malloc(C.size_t(3 * 4))
	if scalesBuf == nil {
		return nil, fmt.Errorf("%w: allocate scales input", ErrSynth)
	}
	defer C.free(scalesBuf)
	sc := unsafe.Slice((*float32)(scalesBuf), 3)
	copy(sc, scales[:])

	errbuf := make([]byte, 1024)
	var out C.VgTensor
	rc := C.vg_run_encoder(s.ptr, (*C.int64_t)(idsBuf), C.int64_t(len(ids)),
		(*C.float)(scalesBuf), &out,
		(*C.char)(unsafe.Pointer(&errbuf[0])), C.size_t(len(errbuf)))
	if rc != 0 {
		return nil, fmt.Errorf("%w: ORT encoder: %s", ErrSynth, cStringBuf(errbuf))
	}
	return &ortTensor{val: out}, nil
}

// runDecoder runs the decoder on a contiguous float32 latent slice. z points
// into ORT-owned memory; C copies only during the synchronous Run call.
func (s *ortSession) runDecoder(z *float32, channels, frames int) (*ortTensor, error) {
	if channels <= 0 || frames <= 0 {
		return nil, fmt.Errorf("%w: invalid decoder window shape %dx%d", ErrSynth, channels, frames)
	}
	errbuf := make([]byte, 1024)
	var out C.VgTensor
	rc := C.vg_run_decoder(s.ptr, (*C.float)(unsafe.Pointer(z)),
		C.int64_t(channels), C.int64_t(frames), &out,
		(*C.char)(unsafe.Pointer(&errbuf[0])), C.size_t(len(errbuf)))
	if rc != 0 {
		return nil, fmt.Errorf("%w: ORT decoder: %s", ErrSynth, cStringBuf(errbuf))
	}
	return &ortTensor{val: out}, nil
}

func cStringBuf(b []byte) string {
	for i, c := range b {
		if c == 0 {
			return string(b[:i])
		}
	}
	return string(b)
}
