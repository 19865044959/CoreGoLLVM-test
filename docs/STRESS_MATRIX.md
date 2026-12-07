# stress 压测矩阵（自动生成）

> 由 `tools/gen_stress_matrix.py` 扫描 `stress/*/scenario.md` 生成；不占 19 维 unit 配额。

| 场景 | 优先级 | 覆盖维度 | requires | 默认时长 | max_workers |
|---|---|---|---|---:|---:|
| a01_pinner_lifecycle | P0 | L18, L07 |  | 60 | 32 |
| a02_fp_abi_matrix | P0 | L17, L11 |  | 60 | 32 |
| a03_cgo_ptrarg_liveness | P1 | L09, L18 | cgo | 60 | 32 |
| a04_worksteal_runnable_storm | P0 | L04, L02 |  | 60 | 8 |
| a05_generic_deep_shapes | P0 | L01, L17 | generics | 60 | 16 |
| a06_iface_embed_itab_churn | P0 | L06, L17 |  | 60 | 16 |
| a07_directive_matrix | P0 | L17, L11 | asm, amd64 | 60 | 8 |
| a08_gfree_stack_pool | P1 | L04, L17 |  | 60 | 16 |
| a09_atomic_ptr_chain_value | P1 | L02, L07, L18 |  | 60 | 16 |
| a10_signal_notify_matrix | P1 | L19, L02 | unix | 60 | 8 |
| a11_math_big_pipeline | P1 | L05, L13 |  | 60 | 8 |
| a12_panic_semantics_matrix | P1 | L17, L18 |  | 60 | 8 |
| a13_slices_sortfunc_delete | P2 | L13, L06, L11 |  | 60 | 8 |
| a14_tinyalloc_span_bits | P1 | L05, L18 |  | 60 | 16 |
| b01_llvm_lifetime_restart | P0 | L17, L11 |  | 60 | 32 |
| b02_llvm_dse_lifetime_goto | P0 | L17, L11 |  | 60 | 32 |
| b03_llvm_itab_load_hoist | P1 | L17, L06, L11 |  | 60 | 32 |
| b04_llvm_musttail_byval_dse | P1 | L17, L11 |  | 60 | 32 |
| b05_llvm_mem2reg_phi | P1 | L17, L11 |  | 60 | 16 |
| b06_gccgo_defer_closure_store | P0 | L17, L11 |  | 60 | 16 |
| b07_gccgo_direct_iface | P0 | L17, L06 | reflect | 60 | 16 |
| b08_gccgo_receiver_snapshot | P1 | L17, L06 |  | 60 | 16 |
| b09_gc_hiter_map_iter | P0 | L13, L17, L18 |  | 60 | 16 |
| b10_gc_struct_copy_wb | P0 | L18, L17 | reflect | 60 | 32 |
| b11_gc_prove_ptr_rewrite | P0 | L17, L11 |  | 60 | 8 |
| b12_gc_atomic_result_reg | P0 | L02, L07, L18 | reflect | 60 | 16 |
| c01_llvm_ptr_equality | P0 | L17, L11 |  | 60 | 32 |
| c02_llvm_init_sink_safepoint | P0 | L17, L11 |  | 60 | 32 |
| c03_llvm_wide_store_slot | P1 | L17, L11 |  | 60 | 32 |
| c04_llvm_jumptable_stackmap | P1 | L17, L11 |  | 60 | 32 |
| c05_llvm_loopcarry_escaped | P1 | L17, L11 |  | 60 | 32 |
| c06_gc_cas_retry_reg | P0 | L02, L07, L18 | reflect | 60 | 16 |
| c07_gc_devirt_stale_type | P1 | L06, L17 |  | 60 | 16 |
| c08_gc_esc_selfassign | P0 | L11, L17 |  | 60 | 16 |
| c09_gc_wb_flag_window | P1 | L18, L17 |  | 60 | 32 |
| c10_gc_append_selfalias | P1 | L13, L17 |  | 60 | 16 |
| c11_gccgo_wb_dirtyslot | P0 | L18, L17 |  | 60 | 16 |
| c12_gccgo_syscall_block_scan | P0 | L04, L17, L19 | unix | 60 | 8 |
| g01_goret_dirty_slot | P0 | L17, L18 |  | 60 | 16 |
| g02_shrink_badpointer | P0 | L04, L17, L18 |  | 60 | 8 |
| g03_goret_via_defer | P1 | L17 |  | 60 | 16 |
| g04_escaped_result_heapaddr | P1 | L18, L17 |  | 60 | 16 |
| g05_multiret_deep_frames | P1 | L17, L04 |  | 60 | 16 |
| g06_parallel_test_harness | P0 | L02, L17, L18 |  | 60 | 512 |
| n01_timer_netpoll_storm | P0 | L19, L04, L02 |  | 60 | 32 |
| n02_map_table_churn | P0 | L13, L18, L06 |  | 60 | 32 |
| n03_gc_lifecycle_finalizer | P0 | L18, L05, L13 |  | 60 | 32 |
| n04_write_barrier_graph | P0 | L18, L05, L17 |  | 60 | 32 |
| n05_trace_pprof_metrics | P1 | L04, L05, L14 |  | 60 | 16 |
| n06_exec_signal_lifecycle | P1 | L02, L04, L19 |  | 60 | 8 |
| n07_cgo_storm | P1 | L05, L09, L17 | cgo | 60 | 8 |
| n08_parser_typecheck | P1 | L01, L05, L16 |  | 60 | 8 |
| n09_lsm_storage | P2 | L02, L05, L13 |  | 60 | 32 |
| n10_mvcc_watch_lease | P2 | L02, L05, L13, L18 |  | 60 | 32 |
| n11_http_tls_conn | P1 | L02, L05, L19 |  | 60 | 64 |
| n12_fuzz_decoder | P2 | L05, L06, L13 |  | 60 | 32 |
| s01_service_soak | P1 | L02, L05, L06, L17, L18, L19 |  | 60 | 64 |
| s02_heap_cycle_soak | P1 | L05, L13, L18 |  | 60 | 32 |
| s03_stack_churn_soak | P1 | L04, L17 |  | 60 | 16 |
| s04_preempt_storm_soak | P0 | L03, L02 |  | 60 | 32 |
| s05_generated_code_soak | P1 | L10, L06, L11, L17 |  | 60 | 32 |
| s06_queue_pipeline_soak | P1 | L02, L13, L19, L17 |  | 60 | 32 |
| u01_wb_boundary_storm | P0 | L18, L05, L17 |  | 60 | 32 |
| u02_preempt_scan_window | P0 | L03, L17, L18 |  | 60 | 32 |
| u03_gc_assist_pressure | P0 | L05, L18 |  | 60 | 32 |
| u04_unsafe_zerocopy_buffer | P0 | L07, L17, L18 |  | 60 | 32 |
| u05_pool_identity_reuse | P0 | L05, L18 |  | 60 | 32 |
| u06_syscall_io_fs | P1 | L19, L05 | unix | 60 | 16 |
| u07_goroutine_spawn_churn | P0 | L04, L17 |  | 60 | 16 |
| u08_panic_stack_interact | P1 | L17, L04 |  | 60 | 8 |
| u09_stack_shrink_cycles | P0 | L04, L17 |  | 60 | 8 |
| u10_multi_gen_config | P1 | L02, L18 |  | 60 | 32 |
| u11_timer_heap_churn | P0 | L19, L04 |  | 60 | 32 |
| u12_map_grow_stress | P0 | L13, L18 |  | 60 | 16 |
| v01_unnamed_multiret_slots | P0 | L17, L18 |  | 60 | 16 |
| v02_namedret_prewrite_gc | P0 | L17, L18 |  | 60 | 16 |
| v03_big_goret_lastarg_gc | P0 | L17 |  | 60 | 16 |
| v04_slot_reuse_unzeroed | P0 | L17, L11 |  | 60 | 16 |
| v05_condinit_aggregate_locals | P0 | L17, L11 |  | 60 | 32 |
| v06_condinit_ptr_arrays | P0 | L17, L11 |  | 60 | 32 |
| v07_switch_partial_init | P0 | L17, L11 |  | 60 | 32 |
| v08_inline_boundary_temps | P0 | L17, L11 |  | 60 | 16 |
| v09_loop_reinit_locals | P0 | L17, L11 |  | 60 | 16 |
| v10_methodvalue_capture_slots | P0 | L17, L06 |  | 60 | 16 |
| w01_abi_arg_boundary_matrix | P0 | L17, L11 |  | 60 | 32 |
| w02_defer_byval_copies | P0 | L17, L04 |  | 60 | 32 |
| w03_map_large_value_gc | P0 | L13, L18, L05 |  | 60 | 16 |
| w04_megaframe_growth | P0 | L04, L17, L05 |  | 60 | 8 |
| w05_goto_cfg_zero_point | P1 | L17, L11 |  | 60 | 32 |
| w06_byval_param_addr_escape | P0 | L17, L18 |  | 60 | 32 |
| w07_goroutine_army_scan | P0 | L04, L17, L18 |  | 60 | 8 |
| w08_chan_large_value_close | P1 | L02, L13, L18 |  | 60 | 32 |
| w09_heap_zero_elim | P0 | L05, L18, L17 |  | 60 | 32 |
| w10_wb_addr_obfuscation | P0 | L18, L07, L17 |  | 60 | 32 |
| w11_stdlib_reflect_pipeline | P1 | L06, L16, L05 | reflect, templates | 60 | 8 |
| w12_giant_select | P1 | L02, L17, L11 |  | 60 | 8 |
| x01_aggregate_statepoint | P0 | L17, L05 |  | 60 | 16 |
| x02_localarray_liveness | P0 | L17, L11 |  | 60 | 16 |
| x03_namedret_defer_rvo | P1 | L17, L04 |  | 60 | 16 |
| x04_lockosthread_stw | P1 | L04, L17 |  | 60 | 32 |
| x05_goexit_panicframe | P0 | L17, L18 |  | 60 | 16 |
| x06_coro_iterpull | P0 | L01, L16, L17 |  | 60 | 16 |
| x07_cgo_panic_deepstack | P0 | L09, L05, L17, L04 | cgo | 60 | 8 |
| x08_signal_altstack | P1 | L09, L19, L17, L04 | cgo | 60 | 8 |
| x09_asm_abi0_stackmap | P0 | L08, L17, L05 | asm, amd64 | 60 | 32 |
| x10_inline_tailcall_pcdata | P0 | L17, L11 |  | 60 | 16 |
| x13_safepoint_matrix | P0 | L17, L18, L05 |  | 60 | 12 |
| x14_weak_resurrect | P1 | L18 |  | 60 | 16 |
| y01_anon_ret_dirty_slot | P0 | L17, L18 |  | 60 | 16 |
| y02_multiret_slots | P0 | L17 |  | 60 | 16 |
| y03_generic_ret_slot | P0 | L01, L17 |  | 60 | 16 |
| y04_rvo_escape_addr | P0 | L11, L17 |  | 60 | 16 |
| y05_iface_tailret_slot | P0 | L17, L06 |  | 60 | 16 |
| y06_stackobj_reuse | P0 | L17, L04 |  | 60 | 16 |
| y07_typedmemmove_gc | P0 | L18, L17 |  | 60 | 16 |
| y08_global_gcprog_storm | P1 | L18, L13 |  | 60 | 16 |
| y09_param_slot_dirty | P1 | L17, L11 |  | 60 | 16 |
| y10_mixed_ret_bombard | P1 | L17, L18, L01 |  | 60 | 16 |
| z01_keepalive_liveness | P0 | L18, L17, L05 |  | 60 | 8 |
| z02_uintptr_directive_forms | P0 | L17, L18 |  | 60 | 8 |
| z03_reflect_makefunc_regabi | P0 | L17, L06, L11 | reflect | 60 | 8 |
| z04_licm_guarded_unsafe | P0 | L11, L17, L07 |  | 60 | 32 |
| z05_opendefer_record_lifecycle | P0 | L17, L18, L04 |  | 60 | 16 |
| z06_cgo_newthread_stackgrowth | P1 | L09, L04, L18 | cgo | 60 | 8 |
| z07_zerorange_mixed_frame | P0 | L17, L11, L05 |  | 60 | 32 |
| z08_escape_heap_to_stack | P0 | L17, L18, L05 |  | 60 | 16 |
| z09_init_time_stackgrowth | P1 | L12, L17, L13 |  | 60 | 8 |

## 覆盖维度计数

- L01: 5
- L02: 17
- L03: 2
- L04: 23
- L05: 28
- L06: 14
- L07: 7
- L08: 1
- L09: 5
- L10: 1
- L11: 33
- L12: 1
- L13: 16
- L14: 1
- L16: 3
- L17: 93
- L18: 48
- L19: 10

共 127 个 stress 场景。
