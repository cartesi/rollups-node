// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package emulator

// #include <stdlib.h>
// #include "cartesi-machine/cm.h"
//
// // A const qualifier on the array typedef cm_hash applies to its elements, so
// // gcc describes a const cm_hash * parameter as a pointer to an unnamed array
// // and cgo then refuses *C.cm_hash there (clang keeps the typedef). These
// // wrappers take const uint8_t *, as go_cm_send_cmio_response in machine.go.
// static inline cm_error go_cm_verify_step_uarch(const cm_machine *m, const uint8_t *before, const char *log,
//     cm_hash *obtained)
// {
//     return cm_verify_step_uarch(m, (const cm_hash *) before, log, obtained);
// }
//
// static inline cm_error go_cm_verify_reset_uarch(const cm_machine *m, const uint8_t *before, const char *log,
//     cm_hash *obtained)
// {
//     return cm_verify_reset_uarch(m, (const cm_hash *) before, log, obtained);
// }
//
// static inline cm_error go_cm_log_send_cmio_response(cm_machine *m, uint16_t reason, const uint8_t *data,
//     uint32_t length, const uint8_t *revert, int32_t log_type, const char **log)
// {
//     return cm_log_send_cmio_response(m, reason, data, length, (const cm_hash *) revert, log_type, log);
// }
//
// static inline cm_error go_cm_verify_send_cmio_response(const cm_machine *m, uint16_t reason, const uint8_t *data,
//     uint32_t length, const uint8_t *before, const char *log, const uint8_t *revert, cm_hash *obtained)
// {
//     return cm_verify_send_cmio_response(m, reason, data, length, (const cm_hash *) before, log,
//         (const cm_hash *) revert, obtained);
// }
import "C"

import (
	"math"
	"unsafe"
)

// LogDisputeUarch executes and verifies one microarchitecture step or reset.
// The verified root is the canonical root, also when reset substitutes a
// rejected input's revert root.
func (m *Machine) LogDisputeUarch(before Hash, reset bool) ([]byte, Hash, error) {
	var result []byte
	var after Hash
	var err error
	m.callCAPI(func() {
		var raw *C.char
		if reset {
			err = newError(C.cm_log_reset_uarch(m.ptr, 0, &raw)) //nolint:gocritic // cgo emits the pointer check.
		} else {
			err = newError(C.cm_log_step_uarch(m.ptr, 0, &raw)) //nolint:gocritic // cgo emits the pointer check.
		}
		if err != nil {
			return
		}

		result = []byte(C.GoString(raw))
		log := C.CString(string(result))
		defer C.free(unsafe.Pointer(log))
		in := (*C.uint8_t)(unsafe.Pointer(&before))
		out := (*C.cm_hash)(unsafe.Pointer(&after))
		if reset {
			err = newError(C.go_cm_verify_reset_uarch(m.ptr, in, log, out))
		} else {
			err = newError(C.go_cm_verify_step_uarch(m.ptr, in, log, out))
		}
	})
	return result, after, err
}

// LogDisputeInput proves CMIO delivery, including the logged no-op of a
// terminal machine. The input boundary is also the possible revert root.
func (m *Machine) LogDisputeInput(reason uint16, data []byte, before Hash) ([]byte, Hash, error) {
	if len(data) > math.MaxUint32 {
		return nil, Hash{}, Error{ErrCodeInvalidArgument, "dispute input is larger than 4GB"}
	}
	var result []byte
	var after Hash
	var err error
	m.callCAPI(func() {
		var raw *C.char
		input := (*C.uint8_t)(unsafe.Pointer(unsafe.SliceData(data)))
		revert := (*C.uint8_t)(unsafe.Pointer(&before))
		//nolint:gocritic // cgo emits duplicate pointer checks.
		err = newError(C.go_cm_log_send_cmio_response(m.ptr, C.uint16_t(reason), input, C.uint32_t(len(data)), revert, 0, &raw))
		if err != nil {
			return
		}

		result = []byte(C.GoString(raw))
		log := C.CString(string(result))
		defer C.free(unsafe.Pointer(log))
		err = newError(C.go_cm_verify_send_cmio_response(m.ptr, C.uint16_t(reason), input, C.uint32_t(len(data)),
			revert, log, revert, (*C.cm_hash)(unsafe.Pointer(&after))))
	})
	return result, after, err
}

// RunUarch advances the microarchitecture to its target or fixed point.
func (m *Machine) RunUarch(target uint64) error {
	var err error
	m.callCAPI(func() {
		err = newError(C.cm_run_uarch(m.ptr, C.uint64_t(target), nil))
	})
	return err
}

// CollectMCycleBundle returns the uncompressed hashes for one periodic bundle.
func (m *Machine) CollectMCycleBundle(offset, log2Period uint64, log2Count int32) ([]byte, error) {
	var result []byte
	var err error
	m.callCAPI(func() {
		var raw *C.char
		//nolint:gocritic // cgo emits duplicate pointer checks.
		err = newError(C.cm_collect_mcycle_bundle(m.ptr, C.uint64_t(offset), C.uint64_t(log2Period), C.int32_t(log2Count), &raw))
		if err == nil {
			result = []byte(C.GoString(raw))
		}
	})
	return result, err
}
