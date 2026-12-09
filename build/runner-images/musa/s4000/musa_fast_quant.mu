// Native mp_22 MUSA quantization & QSA kernels for MTT S4000:
//   1. W4A16 (GPTQ-Int4 / AWQ): GEMV (M<=2) + 128-bit vectorized Dequant -> muBLAS GEMM
//   2. FP8 E4M3 block-wise (128x128): Dense GEMV (M<=4) + Dequant -> muBLAS GEMM
//   3. FP8 E4M3 block-wise MoE: Zero-CPU-sync MUSA-Graph-safe MoE GEMV (w1 & w2)
//   4. FP8 E4M3 per-tensor/channel Dequant -> muBLAS GEMM
//   5. MXFP8 E4M3 + UE8M0 (32-elem block) Dequant -> muBLAS GEMM
//   6. QSA Fast Radix-Select Top-K (kTopK = 512, 2048) for Qwen4Exp / Qwen4Moe
#include <musa_runtime.h>
#include <musa_fp16.h>
#include <musa_bf16.h>
#include <stdint.h>

template <typename T> __device__ __forceinline__ float to_f32(T v);
template <> __device__ __forceinline__ float to_f32<__half>(__half v) { return __half2float(v); }
template <> __device__ __forceinline__ float to_f32<__mt_bfloat16>(__mt_bfloat16 v) { return __bfloat162float(v); }

template <typename T> __device__ __forceinline__ T from_f32(float v);
template <> __device__ __forceinline__ __half from_f32<__half>(float v) { return __float2half(v); }
template <> __device__ __forceinline__ __mt_bfloat16 from_f32<__mt_bfloat16>(float v) { return __float2bfloat16(v); }

// Software FP8 E4M3FN -> float32 decode (works on all MUSA archs including mp_22)
__device__ __forceinline__ float fp8_e4m3_to_f32(uint8_t bits) {
    uint32_t sign = (bits >> 7) & 1u;
    uint32_t exp  = (bits >> 3) & 0xFu;
    uint32_t mant = bits & 0x7u;
    uint32_t f32_bits;
    if (exp == 0) {
        if (mant == 0) {
            f32_bits = sign << 31;
        } else {
            float v = float(mant) * (1.0f / 512.0f);
            return sign ? -v : v;
        }
    } else if (exp == 15 && mant == 7) {
        f32_bits = 0x7FC00000u;
    } else {
        f32_bits = (sign << 31) | ((exp + 120u) << 23) | (mant << 20);
    }
    return __uint_as_float(f32_bits);
}

// ============================================================================
// 1. W4A16 (GPTQ-Int4 / AWQ) Coalesced Split-K GEMV + Vectorized Dequant
// ============================================================================
template <typename T, int MT>
__global__ void w4a16_gemv_coalesced_kernel(
    const T* __restrict__ x,
    const uint32_t* __restrict__ qweight,
    const T* __restrict__ scales,
    const uint32_t* __restrict__ qzeros,
    float* __restrict__ partial,
    T* __restrict__ y,
    int M, int K, int N, int gs, int has_zp, int zp_bias, int split_k
) {
    int tid = threadIdx.x;
    int nb = blockIdx.x * 128 + tid;
    int m_base = blockIdx.y * MT;
    int sk = blockIdx.z;
    int n_pack = N >> 3;
    int num_groups = K / gs;
    int g_start = (num_groups * sk) / split_k;
    int g_end = (num_groups * (sk + 1)) / split_k;

    float acc[MT][8];
    #pragma unroll
    for (int mi = 0; mi < MT; ++mi) {
        #pragma unroll
        for (int b = 0; b < 8; ++b) acc[mi][b] = 0.f;
    }

    __shared__ float xs[MT][128];
    __shared__ float red[MT][128];

    for (int g = g_start; g < g_end; ++g) {
        int k_base = g * gs;
        float qacc[MT][8];
        float xsum_total[MT];
        #pragma unroll
        for (int mi = 0; mi < MT; ++mi) {
            xsum_total[mi] = 0.f;
            #pragma unroll
            for (int b = 0; b < 8; ++b) qacc[mi][b] = 0.f;
        }
        for (int off = 0; off < gs; off += 128) {
            int chunk = (gs - off < 128) ? (gs - off) : 128;
            #pragma unroll
            for (int mi = 0; mi < MT; ++mi) {
                int m = m_base + mi;
                float xv_load = (m < M && tid < chunk) ? to_f32(x[(int64_t)m * K + k_base + off + tid]) : 0.f;
                xs[mi][tid] = xv_load;
                red[mi][tid] = xv_load;
            }
            __syncthreads();
            for (int s = 64; s > 0; s >>= 1) {
                if (tid < s) {
                    #pragma unroll
                    for (int mi = 0; mi < MT; ++mi) red[mi][tid] += red[mi][tid + s];
                }
                __syncthreads();
            }
            #pragma unroll
            for (int mi = 0; mi < MT; ++mi) xsum_total[mi] += red[mi][0];
            if (nb < n_pack) {
                const uint32_t* qw_col = qweight + (int64_t)(k_base + off) * n_pack + nb;
                int j = 0;
                for (; j + 3 < chunk; j += 4) {
                    uint32_t w0 = qw_col[(int64_t)(j) * n_pack];
                    uint32_t w1 = qw_col[(int64_t)(j + 1) * n_pack];
                    uint32_t w2 = qw_col[(int64_t)(j + 2) * n_pack];
                    uint32_t w3 = qw_col[(int64_t)(j + 3) * n_pack];
                    #pragma unroll
                    for (int b = 0; b < 8; ++b) {
                        int sh = b << 2;
                        float q0 = float((w0 >> sh) & 0xFu);
                        float q1 = float((w1 >> sh) & 0xFu);
                        float q2 = float((w2 >> sh) & 0xFu);
                        float q3 = float((w3 >> sh) & 0xFu);
                        #pragma unroll
                        for (int mi = 0; mi < MT; ++mi) {
                            qacc[mi][b] = fmaf(xs[mi][j],     q0, qacc[mi][b]);
                            qacc[mi][b] = fmaf(xs[mi][j + 1], q1, qacc[mi][b]);
                            qacc[mi][b] = fmaf(xs[mi][j + 2], q2, qacc[mi][b]);
                            qacc[mi][b] = fmaf(xs[mi][j + 3], q3, qacc[mi][b]);
                        }
                    }
                }
                for (; j < chunk; ++j) {
                    uint32_t w = qw_col[(int64_t)j * n_pack];
                    #pragma unroll
                    for (int b = 0; b < 8; ++b) {
                        float q = float((w >> (b << 2)) & 0xFu);
                        #pragma unroll
                        for (int mi = 0; mi < MT; ++mi) {
                            qacc[mi][b] = fmaf(xs[mi][j], q, qacc[mi][b]);
                        }
                    }
                }
            }
            __syncthreads();
        }
        if (nb < n_pack) {
            uint32_t qz = has_zp ? qzeros[(int64_t)g * n_pack + nb] : 0u;
            uint4 sc_raw = reinterpret_cast<const uint4*>(scales + (int64_t)g * N + (nb << 3))[0];
            const T* sc = reinterpret_cast<const T*>(&sc_raw);
            #pragma unroll
            for (int b = 0; b < 8; ++b) {
                float s_f = to_f32(sc[b]);
                float z = float(has_zp ? ((qz >> (b << 2)) & 0xFu) : (uint32_t)zp_bias);
                #pragma unroll
                for (int mi = 0; mi < MT; ++mi) {
                    acc[mi][b] = fmaf(s_f, qacc[mi][b] - z * xsum_total[mi], acc[mi][b]);
                }
            }
        }
    }

    if (nb < n_pack) {
        #pragma unroll
        for (int mi = 0; mi < MT; ++mi) {
            int m = m_base + mi;
            if (m >= M) continue;
            if (split_k == 1) {
                T out8[8];
                #pragma unroll
                for (int b = 0; b < 8; ++b) out8[b] = from_f32<T>(acc[mi][b]);
                reinterpret_cast<uint4*>(y + (int64_t)m * N + (nb << 3))[0] = reinterpret_cast<const uint4*>(out8)[0];
            } else {
                float* dst = partial + ((int64_t)sk * M + m) * N + (nb << 3);
                #pragma unroll
                for (int b = 0; b < 8; ++b) dst[b] = acc[mi][b];
            }
        }
    }
}

template <typename T>
__global__ void w4a16_reduce_splitk_kernel(
    const float* __restrict__ partial,
    T* __restrict__ y,
    int total_elems, int split_k
) {
    int idx = blockIdx.x * blockDim.x + threadIdx.x;
    if (idx >= total_elems) return;
    float s = 0.f;
    for (int sk = 0; sk < split_k; ++sk) {
        s += partial[(int64_t)sk * total_elems + idx];
    }
    y[idx] = from_f32<T>(s);
}

template <typename T>
__global__ void w4a16_dequant_kernel(
    const uint32_t* __restrict__ qweight,
    const T* __restrict__ scales,
    const uint32_t* __restrict__ qzeros,
    T* __restrict__ out,
    int K, int N, int gs, int has_zp, int zp_bias
) {
    int n_pack = N >> 3;
    int64_t idx = (int64_t)blockIdx.x * blockDim.x + threadIdx.x;
    if (idx >= (int64_t)K * n_pack) return;
    int k = (int)(idx / n_pack);
    int nb = (int)(idx - (int64_t)k * n_pack);
    int g = k / gs;
    uint32_t qw = qweight[idx];
    uint32_t qz = has_zp ? qzeros[(int64_t)g * n_pack + nb] : 0;
    const T* sc = scales + (int64_t)g * N + (nb << 3);
    T vals[8];
    #pragma unroll
    for (int j = 0; j < 8; ++j) {
        int q = (qw >> (j * 4)) & 0xF;
        int z = has_zp ? ((qz >> (j * 4)) & 0xF) : zp_bias;
        vals[j] = from_f32<T>(float(q - z) * to_f32(sc[j]));
    }
    reinterpret_cast<uint4*>(out + (int64_t)k * N + (nb << 3))[0] = reinterpret_cast<const uint4*>(vals)[0];
}

// Fast 1 KB shared-memory LUT loader (1 cycle per thread for 256 threads, 2 for 128)
__device__ __forceinline__ void init_fp8_lut_128(float* smem_lut, int tid) {
    smem_lut[tid] = fp8_e4m3_to_f32((uint8_t)tid);
    smem_lut[tid + 128] = fp8_e4m3_to_f32((uint8_t)(tid + 128));
}
__device__ __forceinline__ void init_fp8_lut_256(float* smem_lut, int tid) {
    smem_lut[tid] = fp8_e4m3_to_f32((uint8_t)tid);
}

// ============================================================================
// 2. FP8 E4M3 Block-Wise (bn x bk, e.g. 128x128) Dense GEMV + Dequant
// ============================================================================
template <typename T, int MT>
__global__ void fp8_block_gemv_vec_kernel(
    const T* __restrict__ x,          // [M, K]
    const uint8_t* __restrict__ w_fp8,// [N, K], K % 16 == 0, bk % 16 == 0
    const float* __restrict__ scales, // [sn, sk]
    T* __restrict__ y,                // [M, N]
    int M, int N, int K, int bn, int bk, int sk_stride
) {
    __shared__ float lut[256];
    int tid = threadIdx.x;
    init_fp8_lut_128(lut, tid);
    __syncthreads();

    int n_base = blockIdx.x << 2;
    int m_base = blockIdx.y * MT;
    float acc[MT][4];
    #pragma unroll
    for (int mi = 0; mi < MT; ++mi) {
        #pragma unroll
        for (int r = 0; r < 4; ++r) acc[mi][r] = 0.0f;
    }

    int k16_total = K >> 4;
    int bk_shift = (bk == 128) ? 7 : 0;

    const uint4* wp[4];
    const float* sp[4];
    int valid[4];
    #pragma unroll
    for (int r = 0; r < 4; ++r) {
        int n = n_base + r;
        valid[r] = (n < N);
        wp[r] = valid[r] ? reinterpret_cast<const uint4*>(w_fp8 + (int64_t)n * K) : nullptr;
        sp[r] = valid[r] ? (scales + (n / bn) * sk_stride) : nullptr;
    }

    for (int k16 = tid; k16 < k16_total; k16 += 128) {
        int k = k16 << 4;
        int kb = bk_shift ? (k >> 7) : (k / bk);

        uint4 wv[4];
        float scv[4];
        #pragma unroll
        for (int r = 0; r < 4; ++r) {
            if (valid[r]) {
                wv[r] = wp[r][k16];
                scv[r] = sp[r][kb];
            } else {
                wv[r] = make_uint4(0u, 0u, 0u, 0u);
                scv[r] = 0.0f;
            }
        }

        // Process 16 contiguous elements in 4 chunks of 4 elements to keep register pressure tiny
        #pragma unroll
        for (int c = 0; c < 4; ++c) {
            int k4 = (k16 << 2) + c;
            float xv[MT][4];
            #pragma unroll
            for (int mi = 0; mi < MT; ++mi) {
                int m = m_base + mi;
                if (m < M) {
                    uint2 xr = reinterpret_cast<const uint2*>(x + (int64_t)m * K)[k4];
                    const T* xp = reinterpret_cast<const T*>(&xr);
                    xv[mi][0] = to_f32(xp[0]);
                    xv[mi][1] = to_f32(xp[1]);
                    xv[mi][2] = to_f32(xp[2]);
                    xv[mi][3] = to_f32(xp[3]);
                } else {
                    xv[mi][0] = xv[mi][1] = xv[mi][2] = xv[mi][3] = 0.0f;
                }
            }
            #pragma unroll
            for (int r = 0; r < 4; ++r) {
                if (valid[r]) {
                    uint32_t w4 = (c == 0) ? wv[r].x : ((c == 1) ? wv[r].y : ((c == 2) ? wv[r].z : wv[r].w));
                    float sc = scv[r];
                    float wf0 = lut[w4 & 0xFFu] * sc;
                    float wf1 = lut[(w4 >> 8) & 0xFFu] * sc;
                    float wf2 = lut[(w4 >> 16) & 0xFFu] * sc;
                    float wf3 = lut[(w4 >> 24) & 0xFFu] * sc;
                    #pragma unroll
                    for (int mi = 0; mi < MT; ++mi) {
                        acc[mi][r] = fmaf(xv[mi][0], wf0, acc[mi][r]);
                        acc[mi][r] = fmaf(xv[mi][1], wf1, acc[mi][r]);
                        acc[mi][r] = fmaf(xv[mi][2], wf2, acc[mi][r]);
                        acc[mi][r] = fmaf(xv[mi][3], wf3, acc[mi][r]);
                    }
                }
            }
        }
    }

    __shared__ float smem[128][4];
    #pragma unroll
    for (int mi = 0; mi < MT; ++mi) {
        int m = m_base + mi;
        if (m >= M) continue;
        #pragma unroll
        for (int r = 0; r < 4; ++r) smem[tid][r] = acc[mi][r];
        __syncthreads();
        for (int s = 64; s > 0; s >>= 1) {
            if (tid < s) {
                #pragma unroll
                for (int r = 0; r < 4; ++r) smem[tid][r] += smem[tid + s][r];
            }
            __syncthreads();
        }
        if (tid < 4 && valid[tid]) {
            y[(int64_t)m * N + n_base + tid] = from_f32<T>(smem[0][tid]);
        }
        __syncthreads();
    }
}

template <typename T>
__global__ void fp8_block_gemv_kernel(
    const T* __restrict__ x,          // [M, K]
    const uint8_t* __restrict__ w_fp8,// [N, K]
    const float* __restrict__ scales, // [sn, sk]
    T* __restrict__ y,                // [M, N]
    int M, int N, int K, int bn, int bk, int sk_stride
) {
    __shared__ float lut[256];
    int tid = threadIdx.x;
    init_fp8_lut_128(lut, tid);
    __syncthreads();

    int n_base = blockIdx.x << 2;
    int m = blockIdx.y;
    float acc[4] = {0.0f, 0.0f, 0.0f, 0.0f};
    const T* xm = x + (int64_t)m * K;
    int k4_total = K >> 2;
    int bk_shift = (bk == 128) ? 7 : 0;

    // Hoist row pointers and scale row offsets outside the K loop (zero int div!)
    const uint32_t* wp[4];
    const float* sp[4];
    int valid[4];
    #pragma unroll
    for (int r = 0; r < 4; ++r) {
        int n = n_base + r;
        valid[r] = (n < N);
        wp[r] = valid[r] ? reinterpret_cast<const uint32_t*>(w_fp8 + (int64_t)n * K) : nullptr;
        sp[r] = valid[r] ? (scales + (n / bn) * sk_stride) : nullptr;
    }

    for (int k4 = tid; k4 < k4_total; k4 += 128) {
        int k = k4 << 2;
        uint2 x_raw = reinterpret_cast<const uint2*>(xm)[k4];
        const T* xp = reinterpret_cast<const T*>(&x_raw);
        float xv0 = to_f32(xp[0]);
        float xv1 = to_f32(xp[1]);
        float xv2 = to_f32(xp[2]);
        float xv3 = to_f32(xp[3]);
        int kb = bk_shift ? (k >> 7) : (k / bk);

        #pragma unroll
        for (int r = 0; r < 4; ++r) {
            if (valid[r]) {
                float sc = sp[r][kb];
                uint32_t w4 = wp[r][k4];
                float dot = xv0 * lut[w4 & 0xFFu]
                          + xv1 * lut[(w4 >> 8) & 0xFFu]
                          + xv2 * lut[(w4 >> 16) & 0xFFu]
                          + xv3 * lut[(w4 >> 24) & 0xFFu];
                acc[r] += dot * sc;
            }
        }
    }

    __shared__ float smem[128][4];
    #pragma unroll
    for (int r = 0; r < 4; ++r) smem[tid][r] = acc[r];
    __syncthreads();
    for (int s = 64; s > 0; s >>= 1) {
        if (tid < s) {
            #pragma unroll
            for (int r = 0; r < 4; ++r) smem[tid][r] += smem[tid + s][r];
        }
        __syncthreads();
    }
    if (tid < 4 && valid[tid]) {
        y[(int64_t)m * N + n_base + tid] = from_f32<T>(smem[0][tid]);
    }
}

template <typename T>
__global__ void fp8_block_dequant_kernel(
    const uint8_t* __restrict__ w_fp8,
    const float* __restrict__ scales,
    T* __restrict__ out,
    int N, int K, int bn, int bk, int sk_stride
) {
    __shared__ float lut[256];
    init_fp8_lut_256(lut, threadIdx.x);
    __syncthreads();

    int64_t idx4 = (int64_t)blockIdx.x * blockDim.x + threadIdx.x;
    int64_t total4 = ((int64_t)N * K) >> 2;
    if (idx4 >= total4) return;
    int64_t elem = idx4 << 2;
    int n = (int)(elem / K);
    int k = (int)(elem - (int64_t)n * K);
    int nb = (bn == 128) ? (n >> 7) : (n / bn);
    int kb = (bk == 128) ? (k >> 7) : (k / bk);
    float sc = scales[nb * sk_stride + kb];
    uint32_t packed = reinterpret_cast<const uint32_t*>(w_fp8)[idx4];
    T vals[4];
    #pragma unroll
    for (int j = 0; j < 4; ++j) {
        vals[j] = from_f32<T>(lut[(packed >> (j * 8)) & 0xFFu] * sc);
    }
    reinterpret_cast<uint2*>(out + elem)[0] = reinterpret_cast<const uint2*>(vals)[0];
}

// ============================================================================
// 3. FP8 E4M3 Block-Wise MoE GEMV (Zero Host Sync, MUSA-Graph Safe!)
// ============================================================================
template <typename T>
__global__ void fp8_moe_gemv_kernel(
    const T* __restrict__ x,
    const uint8_t* __restrict__ w_fp8,      // [E, N, K]
    const float* __restrict__ scales,       // [E, sn, sk] or [E, N] or [E]
    const int32_t* __restrict__ topk_ids,   // [M * topk]
    const int32_t* __restrict__ expert_map, // [global_E] or nullptr
    const float* __restrict__ topk_weights, // [M * topk] or nullptr
    T* __restrict__ out,                    // [M * topk, N]
    int E, int M, int topk, int N, int K,
    int bn, int bk, int sn_stride, int sk_stride,
    int x_mode, int scale_mode
) {
    __shared__ float lut[256];
    int tid = threadIdx.x;
    init_fp8_lut_128(lut, tid);
    __syncthreads();

    int n_base = blockIdx.x << 2;
    int slot = blockIdx.y;
    int eid = topk_ids[slot];
    if (expert_map != nullptr) {
        eid = (eid >= 0) ? expert_map[eid] : -1;
    }
    if (eid < 0 || eid >= E) {
        if (tid < 4 && (n_base + tid) < N) {
            out[(int64_t)slot * N + n_base + tid] = from_f32<T>(0.0f);
        }
        return;
    }

    int m = (x_mode == 0) ? (slot / topk) : slot;
    const T* xm = x + (int64_t)m * K;
    const uint8_t* we = w_fp8 + (int64_t)eid * N * K;
    const float* se = (scale_mode == 0) ? (scales + (int64_t)eid * sn_stride * sk_stride)
                    : (scale_mode == 1) ? (scales + (int64_t)eid * N)
                                        : (scales + eid);

    int bk_shift = (bk == 128) ? 7 : 0;
    const uint32_t* wp[4];
    const float* sp[4];
    int valid[4];
    #pragma unroll
    for (int r = 0; r < 4; ++r) {
        int n = n_base + r;
        valid[r] = (n < N);
        wp[r] = valid[r] ? reinterpret_cast<const uint32_t*>(we + (int64_t)n * K) : nullptr;
        sp[r] = !valid[r] ? nullptr
              : (scale_mode == 0) ? (se + (n / bn) * sk_stride)
              : (scale_mode == 1) ? (se + n)
                                  : se;
    }

    float acc[4] = {0.0f, 0.0f, 0.0f, 0.0f};
    int k4_total = K >> 2;
    for (int k4 = tid; k4 < k4_total; k4 += 128) {
        int k = k4 << 2;
        uint2 x_raw = reinterpret_cast<const uint2*>(xm)[k4];
        const T* xp = reinterpret_cast<const T*>(&x_raw);
        float xv0 = to_f32(xp[0]);
        float xv1 = to_f32(xp[1]);
        float xv2 = to_f32(xp[2]);
        float xv3 = to_f32(xp[3]);
        int kb = (scale_mode == 0) ? (bk_shift ? (k >> 7) : (k / bk)) : 0;

        #pragma unroll
        for (int r = 0; r < 4; ++r) {
            if (valid[r]) {
                float sc = (scale_mode == 0) ? sp[r][kb] : sp[r][0];
                uint32_t w4 = wp[r][k4];
                float dot = xv0 * lut[w4 & 0xFFu]
                          + xv1 * lut[(w4 >> 8) & 0xFFu]
                          + xv2 * lut[(w4 >> 16) & 0xFFu]
                          + xv3 * lut[(w4 >> 24) & 0xFFu];
                acc[r] += dot * sc;
            }
        }
    }

    __shared__ float smem[128][4];
    #pragma unroll
    for (int r = 0; r < 4; ++r) smem[tid][r] = acc[r];
    __syncthreads();
    for (int s = 64; s > 0; s >>= 1) {
        if (tid < s) {
            #pragma unroll
            for (int r = 0; r < 4; ++r) smem[tid][r] += smem[tid + s][r];
        }
        __syncthreads();
    }
    if (tid < 4 && valid[tid]) {
        float val = smem[0][tid];
        if (topk_weights != nullptr) {
            val *= topk_weights[slot];
        }
        out[(int64_t)slot * N + n_base + tid] = from_f32<T>(val);
    }
}

// ============================================================================
// 4. FP8 E4M3 Per-Tensor / Per-Channel Dequant
// ============================================================================
template <typename T>
__global__ void fp8_scale_dequant_kernel(
    const uint8_t* __restrict__ w_fp8, // [N, K]
    const float* __restrict__ scales,  // [1] if per_channel==0 else [N]
    T* __restrict__ out,               // [N, K]
    int N, int K, int per_channel
) {
    int64_t idx4 = (int64_t)blockIdx.x * blockDim.x + threadIdx.x;
    int64_t total4 = ((int64_t)N * K) >> 2;
    if (idx4 >= total4) return;
    int64_t elem = idx4 << 2;
    int n = (int)(elem / K);
    float sc = per_channel ? scales[n] : scales[0];
    uint32_t packed = reinterpret_cast<const uint32_t*>(w_fp8)[idx4];
    T vals[4];
    #pragma unroll
    for (int j = 0; j < 4; ++j) {
        uint8_t b = (packed >> (j * 8)) & 0xFFu;
        vals[j] = from_f32<T>(fp8_e4m3_to_f32(b) * sc);
    }
    reinterpret_cast<uint2*>(out + elem)[0] = reinterpret_cast<const uint2*>(vals)[0];
}

// ============================================================================
// 5. MXFP8 E4M3 + UE8M0 (32-elem block along K) Dequant
// ============================================================================
template <typename T>
__global__ void mxfp8_dequant_kernel(
    const uint8_t* __restrict__ w_fp8,
    const uint8_t* __restrict__ ue8m0_scales,
    T* __restrict__ out,
    int N, int K
) {
    int64_t idx4 = (int64_t)blockIdx.x * blockDim.x + threadIdx.x;
    int64_t total4 = ((int64_t)N * K) >> 2;
    if (idx4 >= total4) return;
    int64_t elem = idx4 << 2;
    int n = (int)(elem / K);
    int k = (int)(elem - (int64_t)n * K);
    uint8_t e8m0 = ue8m0_scales[(int64_t)n * (K >> 5) + (k >> 5)];
    float sc = (e8m0 == 255) ? 0.0f : __uint_as_float(uint32_t(e8m0) << 23);
    uint32_t packed = reinterpret_cast<const uint32_t*>(w_fp8)[idx4];
    T vals[4];
    #pragma unroll
    for (int j = 0; j < 4; ++j) {
        uint8_t b = (packed >> (j * 8)) & 0xFFu;
        vals[j] = from_f32<T>(fp8_e4m3_to_f32(b) * sc);
    }
    reinterpret_cast<uint2*>(out + elem)[0] = reinterpret_cast<const uint2*>(vals)[0];
}

// ============================================================================
// 6. QSA Radix-Select Fast Top-K (adapted from MooreThreads/vllm-musa for mp_22)
// ============================================================================
namespace fast_topk_detail {
constexpr uint32_t kThreadsPerBlock = 1024;
constexpr size_t kSmemBytes = 8 * 1024 * sizeof(uint32_t);

struct FastTopKParams {
    const float* __restrict__ input;
    const int32_t* __restrict__ row_starts;
    int32_t* __restrict__ indices;
    const int32_t* __restrict__ lengths;
    int64_t input_stride;
};

__device__ __forceinline__ uint8_t convert_to_uint8(float x) {
    const __half h = __float2half_rn(x);
    const uint16_t bits = __half_as_ushort(h);
    const uint16_t key = (bits & 0x8000) ? static_cast<uint16_t>(~bits)
                                         : static_cast<uint16_t>(bits | 0x8000);
    return static_cast<uint8_t>(key >> 8);
}

__device__ __forceinline__ uint32_t convert_to_uint32(float x) {
    const uint32_t bits = __float_as_uint(x);
    return (bits & 0x80000000u) ? ~bits : (bits | 0x80000000u);
}

template <int kTopK>
__device__ __forceinline__ void naive_topk(
    const float* __restrict__ score, int32_t* __restrict__ indice, int32_t length) {
    const int tid = threadIdx.x;
    for (int i = tid; i < kTopK; i += kThreadsPerBlock) {
        indice[i] = (i < length) ? i : -1;
    }
}

template <int kTopK>
__device__ __forceinline__ void radix_select_topk(
    const float* __restrict__ input, int* __restrict__ index, int row_start, int length) {
    int topk = kTopK;
    constexpr int BLOCK_SIZE = kThreadsPerBlock;
    constexpr int RADIX = 256;
    constexpr int SMEM_INPUT_SIZE = kSmemBytes / (2 * sizeof(int));

    alignas(128) __shared__ int s_histogram_buf[2][RADIX + 128];
    alignas(128) __shared__ int s_counter;
    alignas(128) __shared__ int s_threshold_bin_id;
    alignas(128) __shared__ int s_num_input[2];

    auto& s_histogram = s_histogram_buf[0];
    extern __shared__ int s_input_idx[][SMEM_INPUT_SIZE];
    const int tx = threadIdx.x;

    if (tx < RADIX + 1) s_histogram[tx] = 0;
    __syncthreads();

    for (int idx = tx; idx < length; idx += BLOCK_SIZE) {
        const auto bin = convert_to_uint8(input[idx + row_start]);
        ::atomicAdd(&s_histogram[bin], 1);
    }
    __syncthreads();

    const auto run_cumsum = [&] {
#pragma unroll 8
        for (int i = 0; i < 8; ++i) {
            if (tx < RADIX) {
                const int j = 1 << i;
                const int k = i & 1;
                int value = s_histogram_buf[k][tx];
                if (tx < RADIX - j) value += s_histogram_buf[k][tx + j];
                s_histogram_buf[k ^ 1][tx] = value;
            }
            __syncthreads();
        }
    };

    run_cumsum();
    if (tx < RADIX && s_histogram[tx] > topk && s_histogram[tx + 1] <= topk) {
        s_threshold_bin_id = tx;
        s_num_input[0] = 0;
        s_counter = 0;
    }
    __syncthreads();

    const int threshold_bin = s_threshold_bin_id;
    topk -= s_histogram[threshold_bin + 1];

    if (topk == 0) {
        for (int idx = tx; idx < length; idx += BLOCK_SIZE) {
            const int bin = static_cast<int>(convert_to_uint8(input[idx + row_start]));
            if (bin > threshold_bin) {
                const int pos = ::atomicAdd(&s_counter, 1);
                index[pos] = idx;
            }
        }
        __syncthreads();
        return;
    } else {
        __syncthreads();
        if (tx < RADIX + 1) s_histogram[tx] = 0;
        __syncthreads();
        for (int idx = tx; idx < length; idx += BLOCK_SIZE) {
            const float raw_input = input[idx + row_start];
            const int bin = static_cast<int>(convert_to_uint8(raw_input));
            if (bin > threshold_bin) {
                const int pos = ::atomicAdd(&s_counter, 1);
                index[pos] = idx;
            } else if (bin == threshold_bin) {
                const int pos = ::atomicAdd(&s_num_input[0], 1);
                if (pos < SMEM_INPUT_SIZE) {
                    s_input_idx[0][pos] = idx;
                    const uint32_t u = convert_to_uint32(raw_input);
                    ::atomicAdd(&s_histogram[(u >> 24) & 0xFF], 1);
                }
            }
        }
        __syncthreads();
    }

#pragma unroll 4
    for (int round = 0; round < 4; ++round) {
        __shared__ int s_last_remain;
        const int r_idx = round % 2;
        const int _raw_num_input = s_num_input[r_idx];
        const int num_input = (_raw_num_input < SMEM_INPUT_SIZE) ? _raw_num_input : SMEM_INPUT_SIZE;

        run_cumsum();
        if (tx < RADIX && s_histogram[tx] > topk && s_histogram[tx + 1] <= topk) {
            s_threshold_bin_id = tx;
            s_num_input[r_idx ^ 1] = 0;
            s_last_remain = topk - s_histogram[tx + 1];
        }
        __syncthreads();

        const int tb = s_threshold_bin_id;
        topk -= s_histogram[tb + 1];

        if (topk == 0) {
            for (int i = tx; i < num_input; i += BLOCK_SIZE) {
                const int idx = s_input_idx[r_idx][i];
                const int offset = 24 - round * 8;
                const int bin = (convert_to_uint32(input[idx + row_start]) >> offset) & 0xFF;
                if (bin > tb) {
                    const int pos = ::atomicAdd(&s_counter, 1);
                    index[pos] = idx;
                }
            }
            __syncthreads();
            break;
        } else {
            __syncthreads();
            if (tx < RADIX + 1) s_histogram[tx] = 0;
            __syncthreads();
            for (int i = tx; i < num_input; i += BLOCK_SIZE) {
                const int idx = s_input_idx[r_idx][i];
                const float raw_input = input[idx + row_start];
                const int offset = 24 - round * 8;
                const int bin = (convert_to_uint32(raw_input) >> offset) & 0xFF;
                if (bin > tb) {
                    const int pos = ::atomicAdd(&s_counter, 1);
                    index[pos] = idx;
                } else if (bin == tb) {
                    if (round == 3) {
                        const int pos = ::atomicAdd(&s_last_remain, -1);
                        if (pos > 0) index[kTopK - pos] = idx;
                    } else {
                        const int pos = ::atomicAdd(&s_num_input[r_idx ^ 1], 1);
                        if (pos < SMEM_INPUT_SIZE) {
                            s_input_idx[r_idx ^ 1][pos] = idx;
                            const uint32_t u = convert_to_uint32(raw_input);
                            ::atomicAdd(&s_histogram[(u >> (offset - 8)) & 0xFF], 1);
                        }
                    }
                }
            }
            __syncthreads();
        }
    }
}

template <int kTopK>
__global__ __launch_bounds__(fast_topk_detail::kThreadsPerBlock) void fast_topk_kernel(
    const fast_topk_detail::FastTopKParams params) {
    const uint64_t bid = static_cast<uint64_t>(blockIdx.x);
    const int row_start = params.row_starts == nullptr ? 0 : params.row_starts[bid];
    const int length = params.lengths[bid];
    int32_t* indice = params.indices + bid * kTopK;
    const float* score = params.input + bid * params.input_stride;
    if (length <= kTopK) {
        naive_topk<kTopK>(score, indice, length);
    } else {
        radix_select_topk<kTopK>(score, indice, row_start, length);
    }
}
}  // namespace fast_topk_detail

extern "C" {
void launch_w4a16_gemv(const void* x, const void* qw, const void* sc, const void* qz, void* partial, void* y,
                       int M, int K, int N, int gs, int has_zp, int zp_bias, int split_k, int is_bf16, musaStream_t stream) {
    int n_pack = N >> 3;
    int mt = (M <= 1) ? 1 : 2;
    dim3 grid((n_pack + 127) >> 7, (M + mt - 1) / mt, split_k);
    if (is_bf16) {
        if (mt == 1) {
            w4a16_gemv_coalesced_kernel<__mt_bfloat16, 1><<<grid, 128, 0, stream>>>(
                (const __mt_bfloat16*)x, (const uint32_t*)qw, (const __mt_bfloat16*)sc, (const uint32_t*)qz,
                (float*)partial, (__mt_bfloat16*)y, M, K, N, gs, has_zp, zp_bias, split_k);
        } else {
            w4a16_gemv_coalesced_kernel<__mt_bfloat16, 2><<<grid, 128, 0, stream>>>(
                (const __mt_bfloat16*)x, (const uint32_t*)qw, (const __mt_bfloat16*)sc, (const uint32_t*)qz,
                (float*)partial, (__mt_bfloat16*)y, M, K, N, gs, has_zp, zp_bias, split_k);
        }
        if (split_k > 1) {
            int total = M * N;
            w4a16_reduce_splitk_kernel<__mt_bfloat16><<<(total + 255) >> 8, 256, 0, stream>>>((const float*)partial, (__mt_bfloat16*)y, total, split_k);
        }
    } else {
        if (mt == 1) {
            w4a16_gemv_coalesced_kernel<__half, 1><<<grid, 128, 0, stream>>>(
                (const __half*)x, (const uint32_t*)qw, (const __half*)sc, (const uint32_t*)qz,
                (float*)partial, (__half*)y, M, K, N, gs, has_zp, zp_bias, split_k);
        } else {
            w4a16_gemv_coalesced_kernel<__half, 2><<<grid, 128, 0, stream>>>(
                (const __half*)x, (const uint32_t*)qw, (const __half*)sc, (const uint32_t*)qz,
                (float*)partial, (__half*)y, M, K, N, gs, has_zp, zp_bias, split_k);
        }
        if (split_k > 1) {
            int total = M * N;
            w4a16_reduce_splitk_kernel<__half><<<(total + 255) >> 8, 256, 0, stream>>>((const float*)partial, (__half*)y, total, split_k);
        }
    }
}

void launch_w4a16_dequant(const void* qw, const void* sc, const void* qz, void* out,
                          int K, int N, int gs, int has_zp, int zp_bias, int is_bf16, musaStream_t stream) {
    int64_t total = (int64_t)K * (N >> 3);
    int blocks = (int)((total + 255) / 256);
    if (is_bf16)
        w4a16_dequant_kernel<__mt_bfloat16><<<blocks, 256, 0, stream>>>((const uint32_t*)qw, (const __mt_bfloat16*)sc, (const uint32_t*)qz, (__mt_bfloat16*)out, K, N, gs, has_zp, zp_bias);
    else
        w4a16_dequant_kernel<__half><<<blocks, 256, 0, stream>>>((const uint32_t*)qw, (const __half*)sc, (const uint32_t*)qz, (__half*)out, K, N, gs, has_zp, zp_bias);
}

void launch_fp8_block_gemv(const void* x, const void* w_fp8, const void* scales, void* y,
                           int M, int N, int K, int bn, int bk, int sk_stride, int is_bf16, musaStream_t stream) {
    if ((K & 15) == 0 && (bk & 15) == 0) {
        int mt = (M <= 1) ? 1 : ((M <= 2) ? 2 : 4);
        dim3 grid((N + 3) >> 2, (M + mt - 1) / mt);
        if (is_bf16) {
            if (mt == 1)      fp8_block_gemv_vec_kernel<__mt_bfloat16, 1><<<grid, 128, 0, stream>>>((const __mt_bfloat16*)x, (const uint8_t*)w_fp8, (const float*)scales, (__mt_bfloat16*)y, M, N, K, bn, bk, sk_stride);
            else if (mt == 2) fp8_block_gemv_vec_kernel<__mt_bfloat16, 2><<<grid, 128, 0, stream>>>((const __mt_bfloat16*)x, (const uint8_t*)w_fp8, (const float*)scales, (__mt_bfloat16*)y, M, N, K, bn, bk, sk_stride);
            else              fp8_block_gemv_vec_kernel<__mt_bfloat16, 4><<<grid, 128, 0, stream>>>((const __mt_bfloat16*)x, (const uint8_t*)w_fp8, (const float*)scales, (__mt_bfloat16*)y, M, N, K, bn, bk, sk_stride);
        } else {
            if (mt == 1)      fp8_block_gemv_vec_kernel<__half, 1><<<grid, 128, 0, stream>>>((const __half*)x, (const uint8_t*)w_fp8, (const float*)scales, (__half*)y, M, N, K, bn, bk, sk_stride);
            else if (mt == 2) fp8_block_gemv_vec_kernel<__half, 2><<<grid, 128, 0, stream>>>((const __half*)x, (const uint8_t*)w_fp8, (const float*)scales, (__half*)y, M, N, K, bn, bk, sk_stride);
            else              fp8_block_gemv_vec_kernel<__half, 4><<<grid, 128, 0, stream>>>((const __half*)x, (const uint8_t*)w_fp8, (const float*)scales, (__half*)y, M, N, K, bn, bk, sk_stride);
        }
        return;
    }
    dim3 grid((N + 3) >> 2, M);
    if (is_bf16)
        fp8_block_gemv_kernel<__mt_bfloat16><<<grid, 128, 0, stream>>>((const __mt_bfloat16*)x, (const uint8_t*)w_fp8, (const float*)scales, (__mt_bfloat16*)y, M, N, K, bn, bk, sk_stride);
    else
        fp8_block_gemv_kernel<__half><<<grid, 128, 0, stream>>>((const __half*)x, (const uint8_t*)w_fp8, (const float*)scales, (__half*)y, M, N, K, bn, bk, sk_stride);
}

void launch_fp8_block_dequant(const void* w_fp8, const void* scales, void* out,
                              int N, int K, int bn, int bk, int sk_stride, int is_bf16, musaStream_t stream) {
    int64_t total4 = ((int64_t)N * K) >> 2;
    int blocks = (int)((total4 + 255) / 256);
    if (is_bf16)
        fp8_block_dequant_kernel<__mt_bfloat16><<<blocks, 256, 0, stream>>>((const uint8_t*)w_fp8, (const float*)scales, (__mt_bfloat16*)out, N, K, bn, bk, sk_stride);
    else
        fp8_block_dequant_kernel<__half><<<blocks, 256, 0, stream>>>((const uint8_t*)w_fp8, (const float*)scales, (__half*)out, N, K, bn, bk, sk_stride);
}

void launch_fp8_moe_gemv(const void* x, const void* w_fp8, const void* scales,
                         const void* topk_ids, const void* expert_map, const void* topk_weights,
                         void* out, int E, int M, int topk, int N, int K,
                         int bn, int bk, int sn_stride, int sk_stride,
                         int x_mode, int scale_mode, int is_bf16, musaStream_t stream) {
    dim3 grid((N + 3) >> 2, M * topk);
    if (is_bf16)
        fp8_moe_gemv_kernel<__mt_bfloat16><<<grid, 128, 0, stream>>>(
            (const __mt_bfloat16*)x, (const uint8_t*)w_fp8, (const float*)scales,
            (const int32_t*)topk_ids, (const int32_t*)expert_map, (const float*)topk_weights,
            (__mt_bfloat16*)out, E, M, topk, N, K, bn, bk, sn_stride, sk_stride, x_mode, scale_mode);
    else
        fp8_moe_gemv_kernel<__half><<<grid, 128, 0, stream>>>(
            (const __half*)x, (const uint8_t*)w_fp8, (const float*)scales,
            (const int32_t*)topk_ids, (const int32_t*)expert_map, (const float*)topk_weights,
            (__half*)out, E, M, topk, N, K, bn, bk, sn_stride, sk_stride, x_mode, scale_mode);
}

void launch_fp8_scale_dequant(const void* w_fp8, const void* scales, void* out,
                              int N, int K, int per_channel, int is_bf16, musaStream_t stream) {
    int64_t total4 = ((int64_t)N * K) >> 2;
    int blocks = (int)((total4 + 255) / 256);
    if (is_bf16)
        fp8_scale_dequant_kernel<__mt_bfloat16><<<blocks, 256, 0, stream>>>((const uint8_t*)w_fp8, (const float*)scales, (__mt_bfloat16*)out, N, K, per_channel);
    else
        fp8_scale_dequant_kernel<__half><<<blocks, 256, 0, stream>>>((const uint8_t*)w_fp8, (const float*)scales, (__half*)out, N, K, per_channel);
}

void launch_mxfp8_dequant(const void* w_fp8, const void* ue8m0_scales, void* out,
                          int N, int K, int is_bf16, musaStream_t stream) {
    int64_t total4 = ((int64_t)N * K) >> 2;
    int blocks = (int)((total4 + 255) / 256);
    if (is_bf16)
        mxfp8_dequant_kernel<__mt_bfloat16><<<blocks, 256, 0, stream>>>((const uint8_t*)w_fp8, (const uint8_t*)ue8m0_scales, (__mt_bfloat16*)out, N, K);
    else
        mxfp8_dequant_kernel<__half><<<blocks, 256, 0, stream>>>((const uint8_t*)w_fp8, (const uint8_t*)ue8m0_scales, (__half*)out, N, K);
}

int launch_qsa_fast_topk(const void* score, const void* row_starts, void* indices,
                         const void* lengths, int rows, int64_t input_stride, int topk, musaStream_t stream) {
    if (rows <= 0) return 0;
    fast_topk_detail::FastTopKParams params{
        static_cast<const float*>(score),
        static_cast<const int32_t*>(row_starts),
        static_cast<int32_t*>(indices),
        static_cast<const int32_t*>(lengths),
        input_stride
    };
    if (topk == 512) {
        fast_topk_detail::fast_topk_kernel<512>
            <<<static_cast<unsigned>(rows), fast_topk_detail::kThreadsPerBlock,
               fast_topk_detail::kSmemBytes, stream>>>(params);
        return 0;
    } else if (topk == 2048) {
        fast_topk_detail::fast_topk_kernel<2048>
            <<<static_cast<unsigned>(rows), fast_topk_detail::kThreadsPerBlock,
               fast_topk_detail::kSmemBytes, stream>>>(params);
        return 0;
    }
    return -1;
}
}
