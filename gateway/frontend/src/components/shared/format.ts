// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { PortalApiError } from '../../api';
import type { MessageKey, Translation } from './types';

export const errorLabelByCode: Partial<Record<string, MessageKey>> = {
  'auth.invalid_token': 'errorAuthInvalidToken',
  'auth.invalid_credentials': 'errorAuthInvalidCredentials',
  'auth.csrf_required': 'errorAuthCsrfRequired',
  'auth.session_invalid': 'errorAuthSessionInvalid',
  'auth.set_password_token_invalid': 'errorAuthSetPasswordTokenInvalid',
  'auth.password_too_weak': 'errorAuthPasswordTooWeak',
  'auth.totp_invalid': 'errorAuthTotpInvalid',
  'auth.totp_disable_forbidden': 'errorTotpDisableForbidden',
  'admin.user_conflict': 'errorAdminUserConflict',
  'admin.cannot_disable_last_admin': 'errorAdminCannotDisableLastAdmin',
  'admin.user_not_found': 'errorAdminUserNotFound',
  'portal.token_required': 'errorPortalTokenRequired',
  'portal.token_forbidden': 'errorPortalTokenForbidden',
  'portal.token_name_required': 'errorPortalTokenNameRequired',
  'portal.token_name_conflict': 'errorPortalTokenNameConflict',
  'portal.token_status_invalid': 'errorPortalTokenStatusInvalid',
  'portal.token_not_found': 'errorPortalTokenNotFound',
  'portal.token_scope_invalid': 'errorPortalTokenScopeInvalid',
  'portal.token_scope_forbidden': 'errorPortalTokenScopeForbidden',
  'portal.token_model_override_invalid': 'errorPortalTokenModelOverrideInvalid',
  'portal.token_vendor_access_invalid': 'errorTokenVendorAccessInvalid',
  'portal.token_vendor_access_conflict': 'errorTokenVendorAccessConflict',
  'portal.principal_forbidden': 'errorPortalPrincipalForbidden',
  'token.project_not_member': 'errorTokenProjectNotMember',
  'token.not_found': 'errorTokenNotFound',
  // Storage package upload codes (relayed listener answers and create refusals).
  'upload.session_failed': 'errorStorageUploadSessionFailed',
  'upload.hash_mismatch': 'errorStorageUploadHashMismatch',
  'upload.size_exceeded': 'errorStorageUploadSizeExceeded',
  'upload.no_space': 'errorStorageUploadNoSpace',
  'upload.invalid_request': 'errorStorageUploadInvalidRequest',
  'upload.chunk_too_large': 'errorStorageUploadChunkTooLarge',
  'storage.length_required': 'errorStorageLengthRequired',
  'upload.offset_mismatch': 'errorStorageUploadOffsetMismatch',
  'storage.upload_pending': 'errorStorageUploadPending',
  'storage.chunk_incomplete': 'errorStorageChunkIncomplete',
  'storage.agent_unreachable': 'errorStorageAgentUnreachable',
  'storage.agent_bad_response': 'errorStorageAgentBadResponse',
  'upload.io_failed': 'errorStorageUploadIoFailed',
  'upload.unauthorized': 'errorStorageUploadUnauthorized',
  'storage.upload_invalid': 'errorStorageUploadInvalid',
  'storage.version_not_allowed': 'errorStorageVersionNotAllowed',
  'storage.dir_not_configured': 'errorStorageDirNotConfigured',
  'storage.space_unknown': 'errorStorageSpaceUnknown',
  'storage.space_insufficient': 'errorStorageSpaceInsufficient',
  'storage.no_secure_path': 'errorStorageNoSecurePath',
  'storage.package_exists': 'errorStoragePackageExists',
  'storage.package_busy': 'errorStoragePackageBusy',
  'storage.manage_forbidden': 'errorStorageManageForbidden',
  'storage.upload_not_found': 'errorStorageUploadNotFound',
  'storage.job_finished': 'errorStorageJobFinished',
  'storage.secret_key_required': 'errorStorageSecretKeyRequired',
  'storage.hf_listing_expired': 'errorStorageHFListingExpired',
  'storage.hf_listing_not_ready': 'errorStorageHFListingNotReady',
  'storage.hf_invalid_repo': 'errorStorageHFInvalidRepo',
  'storage.hf_listing_limit': 'errorStorageHFListingLimit',
  'storage.hf_import_invalid': 'errorStorageHFImportInvalid',
  'hf.invalid_repo': 'errorHFInvalidRepo',
  'hf.invalid_request': 'errorHFInvalidRequest',
  'hf.not_found': 'errorHFNotFound',
  'hf.unauthorized': 'errorHFUnauthorized',
  'hf.rate_limited': 'errorHFRateLimited',
  'hf.unavailable': 'errorHFUnavailable',
  'hf.bad_response': 'errorHFBadResponse',
  'hf.hash_mismatch': 'errorHFHashMismatch',
  'hf.size_mismatch': 'errorHFSizeMismatch',
  'hf.io_failed': 'errorHFIoFailed',
  'hf.no_space': 'errorHFNoSpace',
  'hf.result_mismatch': 'errorHFResultMismatch',
  'job.agent_silent': 'errorJobAgentSilent',
  'job.failed': 'errorJobFailed',
  'job.snapshot_invalid': 'errorJobSnapshotInvalid',
  'job.cancelled': 'errorJobCancelled',
  'job.cancelled_installed': 'errorJobCancelledInstalled',
  'upload.expired': 'errorUploadExpired',
  'upload.result_mismatch': 'errorUploadResultMismatch',
  'upload.invalid_session': 'errorUploadInvalidSession',
  'upload.session_unknown': 'errorUploadSessionUnknown',
  'package.files_missing': 'errorPackageFilesMissing',
  'copy.target_not_configured': 'errorCopyTargetNotConfigured',
  'copy.kind_not_configured': 'errorCopyKindNotConfigured',
  'copy.no_network_path': 'errorCopyNoNetworkPath',
  'copy.space_unknown': 'errorCopySpaceUnknown',
  'copy.space_insufficient': 'errorCopySpaceInsufficient',
  'copy.already_running': 'errorCopyAlreadyRunning',
  'storage.copy_failed': 'errorStorageCopyFailed',
  'storage.package_not_ready': 'errorStoragePackageNotReady',
  'storage.copy_invalid': 'errorStorageCopyInvalid',
  'copy.package_deleted': 'errorCopyPackageDeleted',
  'copy.grant_expired': 'errorCopyGrantExpired',
  'copy.secret_unavailable': 'errorCopySecretUnavailable',
  'copy.result_invalid': 'errorCopyResultInvalid',
  'job.server_deleted': 'errorJobServerDeleted',
  'copy.hash_mismatch': 'errorCopyHashMismatch',
  'copy.size_mismatch': 'errorCopySizeMismatch',
  'copy.source_changed': 'errorCopySourceChanged',
  'copy.source_unreachable': 'errorCopySourceUnreachable',
  'copy.already_present': 'errorCopyAlreadyPresent',
  'copy.collision': 'errorCopyCollision',
  'copy.refused': 'errorCopyRefused',
  'copy.plaintext_refused': 'errorCopyPlaintextRefused',
  'copy.tls_verify_failed': 'errorCopyTlsVerifyFailed',
  'copy.secret_missing': 'errorCopySecretMissing',
  'install.target_exists': 'errorInstallTargetExists',
  'install.no_space': 'errorInstallNoSpace',
  'install.space_unknown': 'errorInstallSpaceUnknown',
  'install.package_in_use': 'errorInstallPackageInUse',
  'install.ledger_unavailable': 'errorInstallLedgerUnavailable',
  'storage.installed_packages_unsupported': 'errorStorageInstalledPackagesUnsupported',
  'storage.installed_package_not_found': 'errorStorageInstalledPackageNotFound',
  'storage.package_not_found': 'errorStoragePackageNotFound',
  'storage.upload_failed': 'errorStorageUploadFailed',
  'storage.catalog_failed': 'errorStorageCatalogFailed',
  'storage.hf_failed': 'errorStorageHFFailed',
  'storage.installed_failed': 'errorStorageInstalledFailed',
  'storage.job_failed': 'errorStorageJobFailed',
  'storage.invalid_limit': 'errorStorageInvalidLimit',
  'storage.delete_failed': 'errorStorageDeleteFailed',
  'storage.package_path_exists': 'errorStoragePackagePathExists',
  // The storage mirror: the API error rows (portalMirrorErrRows), the run,
  // fill and cache-delete codes the prefill panel shows, the agents' entry and
  // fill codes, and mirror.no_network_path (a source without a reachable
  // server). storage.manage_forbidden is labelled above.
  'mirror.not_found': 'errorMirrorNotFound',
  'mirror.name_taken': 'errorMirrorNameTaken',
  'mirror.name_invalid': 'errorMirrorNameInvalid',
  'mirror.type_unknown': 'errorMirrorTypeUnknown',
  'mirror.config_invalid': 'errorMirrorConfigInvalid',
  'mirror.profile_conflict': 'errorMirrorProfileConflict',
  'mirror.profile_primary': 'errorMirrorProfilePrimary',
  'mirror.profile_target_invalid': 'errorMirrorProfileTargetInvalid',
  'mirror.source_in_use': 'errorMirrorSourceInUse',
  'mirror.profile_in_use': 'errorMirrorProfileInUse',
  'mirror.prefill_running': 'errorMirrorPrefillRunning',
  'mirror.no_resolver': 'errorMirrorNoResolver',
  'mirror.secret_key_required': 'errorMirrorSecretKeyRequired',
  'mirror.not_ai_server': 'errorMirrorNotAiServer',
  'mirror.not_storage_server': 'errorMirrorNotStorageServer',
  'mirror.request_failed': 'errorMirrorRequestFailed',
  'mirror.prefill_too_large': 'errorMirrorPrefillTooLarge',
  'mirror.prefill_stalled': 'errorMirrorPrefillStalled',
  'mirror.prefill_superseded': 'errorMirrorPrefillSuperseded',
  'mirror.prefill_failed': 'errorMirrorPrefillFailed',
  'mirror.resolver_lost': 'errorMirrorResolverLost',
  'mirror.delete_stalled': 'errorMirrorDeleteStalled',
  'mirror.cache_list_unsupported': 'errorMirrorCacheListUnsupported',
  'mirror.cache_list_limit': 'errorMirrorCacheListLimit',
  'mirror.cache_list_expired': 'errorMirrorCacheListExpired',
  'mirror.source_unknown': 'errorMirrorSourceUnknown',
  'mirror.upstream_failed': 'errorMirrorUpstreamFailed',
  'mirror.no_network_path': 'errorMirrorNoNetworkPath',
  'mirror.port_unavailable': 'errorMirrorPortUnavailable',
  'mirror.bad_request': 'errorMirrorBadRequest',
  'mirror.method_not_allowed': 'errorMirrorMethodNotAllowed',
  'mirror.host_not_allowed': 'errorMirrorHostNotAllowed',
  'mirror.integrity_failed': 'errorMirrorIntegrityFailed',
  'mirror.integrity_unknown': 'errorMirrorIntegrityUnknown',
  'mirror.io_failed': 'errorMirrorIoFailed',
  'mirror.prefill_no_wheel': 'errorMirrorPrefillNoWheel',
  'mirror.prefill_resolve_failed': 'errorMirrorPrefillResolveFailed',
  'mirror.prefill_tool_missing': 'errorMirrorPrefillToolMissing',
  'mirror.prefill_type_unsupported': 'errorMirrorPrefillTypeUnsupported',
  'mirror.source_forbidden': 'errorMirrorSourceForbidden',
  'mirror.space_exhausted': 'errorMirrorSpaceExhausted',
  'mirror.unauthorized': 'errorMirrorUnauthorized',
  'install.record_failed': 'errorInstallRecordFailed',
  'archive.listing_mismatch': 'errorArchiveListingMismatch',
  'archive.corrupt': 'errorArchiveCorrupt',
  'archive.duplicate': 'errorArchiveDuplicate',
  'archive.format': 'errorArchiveFormat',
  'archive.special_file': 'errorArchiveSpecialFile',
  'archive.symlink': 'errorArchiveSymlink',
  'archive.too_large': 'errorArchiveTooLarge',
  'archive.too_many_entries': 'errorArchiveTooManyEntries',
  'archive.unsafe_path': 'errorArchiveUnsafePath',
  'archive.zip': 'errorArchiveZip',
  'copy.bad_response': 'errorCopyBadResponse',
  'copy.file_unknown': 'errorCopyFileUnknown',
  'copy.grant_unknown': 'errorCopyGrantUnknown',
  'copy.invalid_job': 'errorCopyInvalidJob',
  'copy.io_failed': 'errorCopyIoFailed',
  'copy.range_invalid': 'errorCopyRangeInvalid',
  'copy.source_refused': 'errorCopySourceRefused',
  'copy.unauthorized': 'errorCopyUnauthorized',
  'copy.helper_unavailable': 'errorCopyHelperUnavailable',
  'copy.platform_mismatch': 'errorCopyPlatformMismatch',
  'copy.scripts_not_allowed': 'errorCopyScriptsNotAllowed',
  'copy.scripts_unsupported': 'errorCopyScriptsUnsupported',
  'install.entrypoint_missing': 'errorInstallEntrypointMissing',
  'install.package_changed': 'errorInstallPackageChanged',
  'install.platform_mismatch': 'errorInstallPlatformMismatch',
  'install.script_failed': 'errorInstallScriptFailed',
  'install.script_interrupted': 'errorInstallScriptInterrupted',
  'install.script_root_refused': 'errorInstallScriptRootRefused',
  'install.script_timeout': 'errorInstallScriptTimeout',
  'install.scripts_not_allowed': 'errorInstallScriptsNotAllowed',
  'install.snapshot_too_large': 'errorInstallSnapshotTooLarge',
  'install.wsl_helper_unavailable': 'errorInstallWslHelperUnavailable',
  'install.wsl_target_unknown': 'errorInstallWslTargetUnknown',
  'helper.bad_args': 'errorHelperBadArgs',
  'helper.bad_path': 'errorHelperBadPath',
  'helper.cancelled': 'errorHelperCancelled',
  'helper.protocol': 'errorHelperProtocol',
  'helper.root_missing': 'errorHelperRootMissing',
  'helper.root_refused': 'errorHelperRootRefused',
  'archive.descriptor_invalid': 'errorArchiveDescriptorInvalid',
  'server.not_found': 'errorServerNotFound',
  'server.forbidden': 'errorServerForbidden',
  'server.name_required': 'errorServerNameRequired',
  'server.domain_required': 'errorServerDomainRequired',
  'server.status_invalid': 'errorServerStatusInvalid',
  'server.owner_invalid': 'errorServerOwnerInvalid',
  'server.role_right_missing': 'errorServerRoleRightMissing',
  'server.role_in_use': 'errorServerRoleInUse',
  'server.roles_empty': 'errorServerRolesEmpty',
  'server.role_unknown': 'errorServerRoleUnknown',
  'agent_token.conflict': 'errorAgentTokenConflict',
  'agent_token.request_failed': 'errorAgentTokenRequestFailed',
  'application.not_found': 'errorApplicationNotFound',
  'application.type_invalid': 'errorApplicationTypeInvalid',
  'application.scheme_invalid': 'errorApplicationSchemeInvalid',
  'application.port_invalid': 'errorApplicationPortInvalid',
  'application.flavor_invalid': 'errorApplicationFlavorInvalid',
  'application.status_invalid': 'errorApplicationStatusInvalid',
  'application.port_conflict': 'errorApplicationConflict',
  'application.sync_failed': 'errorApplicationSyncFailed',
  'mapping.not_found': 'errorMappingNotFound',
  'mapping.gateway_name_required': 'errorMappingGatewayNameRequired',
  'mapping.app_name_required': 'errorMappingAppNameRequired',
  'mapping.gateway_name_conflict': 'errorMappingGatewayNameConflict',
  'mapping.status_invalid': 'errorMappingStatusInvalid',
  // Agent-runtime-manager (task 19+): runtime specs, co-residency, GPU
  // budgets, and the managed-runtime-only application gate. Read verbatim
  // from the Go sentinels in portal/service_runtime.go and the errRow tables
  // in gateway/portal_runtime_endpoints.go, portal_application_endpoints.go,
  // and portal_server_endpoints.go -- not guessed from memory.
  'runtime_spec.not_found': 'errorRuntimeSpecNotFound',
  'runtime_spec.binary_required': 'errorRuntimeSpecBinaryRequired',
  'runtime_spec.args_invalid': 'errorRuntimeSpecArgsInvalid',
  'runtime_spec.env_invalid': 'errorRuntimeSpecEnvInvalid',
  'runtime_spec.gpu_invalid': 'errorRuntimeSpecGpuInvalid',
  'runtime_spec.tuning_invalid': 'errorRuntimeSpecTuningInvalid',
  'runtime_spec.admin_state_invalid': 'errorRuntimeSpecAdminStateInvalid',
  'runtime_spec.visible_devices_no_gpus': 'errorRuntimeSpecVisibleDevicesNoGpus',
  'runtime_spec.visible_devices_conflict': 'errorRuntimeSpecVisibleDevicesConflict',
  'runtime_spec.visible_devices_args_no_placeholder':
    'errorRuntimeSpecVisibleDevicesArgsNoPlaceholder',
  'runtime_spec.application_not_server_agent': 'errorRuntimeSpecApplicationNotServerAgent',
  // Issue #81 part 2 (design D10): the three refusals part 1 introduced. THREE
  // distinct labels on purpose -- the whole-map "reuses a label for two codes
  // only where that is deliberate" invariant below fails on a shared one, and
  // it would be right to: the 400 tells the operator their own body is
  // contradictory, the 409 tells them this application's stored type is, and
  // the runtime_spec one names a kind that may have been DETECTED rather than
  // typed. Read verbatim from the Go errRow tables, not guessed.
  'application.responses_live_timings_unsupported':
    'errorApplicationResponsesLiveTimingsUnsupported',
  'application.responses_live_timings_conflict': 'errorApplicationResponsesLiveTimingsConflict',
  'runtime_spec.responses_live_timings_unsupported':
    'errorRuntimeSpecResponsesLiveTimingsUnsupported',
  // #373 phase 2: decisions_mode passthrough is refused for llama.cpp. Three
  // labels, for the same reason as the live-timings trio above.
  'application.decisions_passthrough_unsupported':
    'errorApplicationDecisionsPassthroughUnsupported',
  'application.decisions_passthrough_conflict': 'errorApplicationDecisionsPassthroughConflict',
  'runtime_spec.decisions_passthrough_unsupported':
    'errorRuntimeSpecDecisionsPassthroughUnsupported',
  // #373 phase 4: systemone_mode translate is refused for llama.cpp and
  // vllm_sr. Three labels, as for the passthrough trio above.
  'application.systemone_translate_unsupported': 'errorApplicationSystemOneTranslateUnsupported',
  'application.systemone_translate_conflict': 'errorApplicationSystemOneTranslateConflict',
  'runtime_spec.systemone_translate_unsupported': 'errorRuntimeSpecSystemOneTranslateUnsupported',
  // #380: emulate is refused for kinds that cannot answer by emulation.
  'application.decision_emulation_unsupported': 'errorApplicationDecisionEmulationUnsupported',
  'application.decision_emulation_conflict': 'errorApplicationDecisionEmulationConflict',
  'runtime_spec.decision_emulation_unsupported': 'errorRuntimeSpecDecisionEmulationUnsupported',
  'runtime_coresidency.pair_invalid': 'errorRuntimeCoresidencyPairInvalid',
  'runtime_coresidency.mode_invalid': 'errorRuntimeCoresidencyModeInvalid',
  'server.gpu_budget_invalid': 'errorServerGpuBudgetInvalid',
  'server.runtime_limit_invalid': 'errorServerRuntimeLimitInvalid',
  'application.managed_runtime_only': 'errorApplicationManagedRuntimeOnly',
  'application.server_agent_exists': 'errorApplicationServerAgentExists',
  'benchmark.already_running': 'errorBenchmarkAlreadyRunning',
  'benchmark.server_in_use': 'errorBenchmarkServerInUse',
  'benchmark.no_models': 'errorBenchmarkNoModels',
  // writeBenchmarkError's 500 fallback (gateway/benchmark_endpoints.go): a
  // store read failed before the run started.
  'benchmark.request_failed': 'errorBenchmarkRequestFailed',
  // The starters' refusals before the reservation (benchmarkErrRows): a run
  // that would send an images-only (or, as benchmark.audio_only, an audio-only;
  // as benchmark.decisions_only, a decisions-only) mapping a chat prompt; an
  // images-only, audio-only or decisions-only agent mapping whose agent does
  // not report runtime_ensure (the Load, and the VRAM probe under the same
  // code); a Load of a force_stopped launch spec. The model list's
  // `load_refusal` reuses these labels as the disabled Load action's tooltip.
  'benchmark.images_only': 'errorBenchmarkImagesOnly',
  'benchmark.audio_only': 'errorBenchmarkAudioOnly',
  'benchmark.decisions_only': 'errorBenchmarkDecisionsOnly',
  // A run with nothing it can measure as audio: the speech run with no
  // speech target, or a speed/capacity/both scope whose audio-only models
  // cannot be measured yet (beside images-only ones or not). The gateway
  // words those cases apart; this one label states them all.
  'benchmark.speech_unavailable': 'errorBenchmarkSpeechUnavailable',
  'benchmark.agent_ensure_unsupported': 'errorBenchmarkAgentEnsureUnsupported',
  'benchmark.spec_force_stopped': 'errorBenchmarkSpecForceStopped',
  // The VRAM benchmark's precondition refusals (409 at the trigger), read
  // verbatim from the Go constants in gateway/benchmark_vram_isolation.go and
  // gateway/benchmark_vram_confidence.go.
  'benchmark.vram_not_agent_managed': 'errorBenchmarkVramNotAgentManaged',
  'benchmark.vram_isolation_unavailable': 'errorBenchmarkVramIsolationUnavailable',
  'benchmark.vram_no_gpu_samples': 'errorBenchmarkVramNoGpuSamples',
  'benchmark.vram_isolation_blocked': 'errorBenchmarkVramIsolationBlocked',
  'benchmark.vram_declared_gpu_missing': 'errorBenchmarkVramDeclaredGpuMissing',
  // A llama.cpp RPC cluster holds or has reserved a member on the server: the
  // drain cannot stop a member (only its head can), so the run would measure
  // beside it.
  'benchmark.vram_cluster_member_held': 'errorBenchmarkVramClusterMemberHeld',
  // A launch-spec write refused because a benchmark run is holding that
  // server: one override click mid-run is what contaminates its measurement.
  'runtime_spec.server_benchmarking': 'errorRuntimeSpecServerBenchmarking',
  // #257: a config_files list the service refused (portalRuntimeSpecErrRows,
  // gateway/portal_runtime_endpoints.go). The 400's own message names the
  // file and the rule, but a mapped code renders THIS label instead of it, so
  // the label states every rule rather than one.
  'runtime_spec.config_files_invalid': 'errorRuntimeSpecConfigFilesInvalid',
  // #430: a log_files list the service refused (portalRuntimeSpecErrRows).
  // As above, the label replaces the 400's own message, so it states every
  // rule of validateRuntimeSpecLogFiles rather than one.
  'runtime_spec.log_files_invalid': 'errorRuntimeSpecLogFilesInvalid',
  // #340: the instance settings' two refusals (portalRuntimeSpecErrRows): a
  // minimum above a set maximum or a count above the agent's cap of 64, and a
  // replicable spec on a fixed listen_port.
  'runtime_spec.instances_invalid': 'errorRuntimeSpecInstancesInvalid',
  'runtime_spec.instances_need_ephemeral_port': 'errorRuntimeSpecInstancesNeedEphemeralPort',
  // The live-status Start's and Stop's refusals (POST .../runtime/start and
  // .../runtime/stop): the gateway's own codes (the codeRuntime* constants in
  // gateway/runtime_actions.go) and the agent router's refusals it passes
  // through with the agent's code (runtimeAgentCodes there). Both actions also
  // meet runtime_spec.server_benchmarking above. runtime.agent_feature_missing
  // carries the missing feature's name beside its code, which
  // formatPortalError puts into the sentence when it is there.
  'runtime.admin_stopped': 'errorRuntimeAdminStopped',
  'runtime.max_instances_reached': 'errorRuntimeMaxInstancesReached',
  'runtime.agent_feature_missing': 'errorRuntimeAgentFeatureMissing',
  'runtime.agent_unavailable': 'errorRuntimeAgentUnavailable',
  'runtime.agent_timeout': 'errorRuntimeAgentTimeout',
  'runtime.agent_error': 'errorRuntimeAgentError',
  'runtime.instance_invalid': 'errorRuntimeInstanceInvalid',
  'runtime.action_failed': 'errorRuntimeActionFailed',
  'runtime.instance_no_capacity': 'errorRuntimeInstanceNoCapacity',
  'runtime.instance_demand_unknown': 'errorRuntimeInstanceDemandUnknown',
  'runtime.instance_protected': 'errorRuntimeInstanceProtected',
  'runtime.instance_not_highest': 'errorRuntimeInstanceNotHighest',
  'runtime.model_not_managed': 'errorRuntimeModelNotManaged',
  'runtime.admission_blocked': 'errorRuntimeAdmissionBlocked',
  'runtime.start_timeout': 'errorRuntimeStartTimeout',
  'runtime.start_failed': 'errorRuntimeStartFailed',
  'runtime.not_permitted': 'errorRuntimeNotPermitted',
  'runtime.upstream_gone': 'errorRuntimeUpstreamGone',
  'runtime_spec.cluster_member_mode_invalid': 'errorClusterMemberModeInvalid',
  'runtime_spec.cluster_network_invalid': 'errorClusterNetworkInvalid',
  'runtime_spec.cluster_transport_invalid': 'errorClusterTransportInvalid',
  'runtime_spec.cluster_type_invalid': 'errorClusterTypeInvalid',
  'runtime_spec.cluster_rpc_placeholder_missing': 'errorClusterRpcPlaceholderMissing',
  'runtime_spec.cluster_rpc_twice': 'errorClusterRpcTwice',
  'runtime_spec.cluster_rpc_placeholder_without_cluster':
    'errorClusterRpcPlaceholderWithoutCluster',
  'runtime_spec.cluster_device_list_missing_rpc': 'errorClusterDeviceListMissingRpc',
  'runtime_spec.cluster_device_order': 'errorClusterDeviceOrder',
  'runtime_spec.cluster_members_required': 'errorClusterMembersRequired',
  'runtime_spec.cluster_head_replicable': 'errorClusterHeadReplicable',
  'runtime_spec.cluster_startup_timeout_required': 'errorClusterStartupTimeoutRequired',
  'runtime_spec.cluster_member_server_twice': 'errorClusterMemberServerTwice',
  'runtime_spec.cluster_member_on_head_server': 'errorClusterMemberOnHeadServer',
  'runtime_spec.cluster_member_spec_taken': 'errorClusterMemberSpecTaken',
  'runtime_spec.cluster_member_spec_disabled': 'errorClusterMemberSpecDisabled',
  'runtime_spec.cluster_member_rpc_disabled': 'errorClusterMemberRpcDisabled',
  'runtime_spec.cluster_member_no_matching_binary': 'errorClusterMemberNoMatchingBinary',
  'runtime_spec.cluster_version_mismatch': 'errorClusterVersionMismatch',
  'runtime_spec.cluster_mesh_unavailable': 'errorClusterMeshUnavailable',
  'runtime_spec.cluster_lan_address_required': 'errorClusterLanAddressRequired',
  'runtime_spec.cluster_direct_unavailable': 'errorClusterDirectUnavailable',
  'runtime_spec.cluster_member_budget_required': 'errorClusterMemberBudgetRequired',
  'runtime_spec.cluster_tensor_split_required': 'errorClusterTensorSplitRequired',
  'runtime_spec.cluster_head_binary_version_unknown': 'errorClusterHeadBinaryVersionUnknown',
  'runtime_spec.cluster_port_exhausted': 'errorClusterPortExhausted',
  'runtime_spec.cluster_flag_equals_form': 'errorClusterFlagEqualsForm',
  'runtime_spec.port_conflicts_rpc_member': 'errorRuntimeSpecPortConflictsRpcMember',
  'runtime_spec.device_backend_invalid': 'errorRuntimeSpecDeviceBackendInvalid',
  'runtime_spec.execution_mode_invalid': 'errorRuntimeSpecExecutionModeInvalid',
  'runtime_spec.wsl_distro_invalid': 'errorRuntimeSpecWSLDistroInvalid',
  'runtime_spec.process_tree_invalid': 'errorRuntimeSpecProcessTreeInvalid',
  'runtime_spec.process_tree_unsupported': 'errorRuntimeSpecProcessTreeUnsupported',
  'runtime_spec.wsl_path_not_linux': 'errorRuntimeSpecWSLPathNotLinux',
  'runtime_spec.wsl_cluster_unsupported': 'errorRuntimeSpecWSLClusterUnsupported',
  'runtime_spec.member_flag_reserved': 'errorRuntimeSpecMemberFlagReserved',
  'runtime_spec.member_vram_estimate_required': 'errorRuntimeSpecMemberVramEstimateRequired',
  'rpc_member_spec.not_found': 'errorRpcMemberSpecNotFound',
  'rpc_member_spec.request_failed': 'errorRpcMemberSpecRequestFailed',
  'binary.path_invalid': 'errorBinaryPathInvalid',
  'binary.kind_invalid': 'errorBinaryKindInvalid',
  'binary.version_invalid': 'errorBinaryVersionInvalid',
  'binary.not_found': 'errorBinaryNotFound',
  'binary.agent_owned': 'errorBinaryAgentOwned',
  'binary.request_failed': 'errorBinaryRequestFailed',
  'settings.netbird_direct_cluster_exists': 'errorSettingsNetbirdDirectClusterExists',
  'server.lan_address_invalid': 'errorServerLanAddressInvalid',
  'server.lan_source_invalid': 'errorServerLanSourceInvalid',
  'server.lan_interface_required': 'errorServerLanInterfaceRequired',
  'runtime.cluster_lan_interface_missing': 'errorClusterLanInterfaceMissing',
  'runtime.cluster_lan_ack_required': 'errorClusterLanAckRequired',
  'runtime.cluster_member_in_use': 'errorClusterMemberInUse',
  'runtime.cluster_start_failed': 'errorClusterStartFailed',
  'runtime.cluster_unavailable': 'errorClusterUnavailable',
  'runtime.cluster_member_unused': 'errorClusterMemberUnused',
  'runtime.cluster_config_unacknowledged': 'errorClusterConfigUnacknowledged',
  'runtime.cluster_head_disabled': 'errorClusterHeadDisabled',
  'runtime.cluster_start_cancelled': 'errorClusterStartCancelled',
  'runtime.cluster_stopping': 'errorClusterStopping',
  'runtime.cluster_agent_too_old': 'errorClusterAgentTooOld',
  'runtime.cluster_address_unknown': 'errorClusterAddressUnknown',
  'runtime.cluster_direct_unavailable': 'errorClusterDirectUnavailable',
  'runtime.cluster_member_consent_withdrawn': 'errorClusterMemberConsentWithdrawn',
  'runtime.cluster_member_disabled': 'errorClusterMemberDisabled',
  'runtime.cluster_member_missing': 'errorClusterMemberMissing',
  'runtime.cluster_member_no_matching_binary': 'errorClusterMemberNoMatchingBinary',
  'runtime.cluster_member_spec_invalid': 'errorClusterMemberSpecInvalid',
  'runtime.cluster_member_unmanaged': 'errorClusterMemberUnmanaged',
  'runtime.cluster_mesh_unavailable': 'errorClusterMeshUnavailable',
  'runtime.cluster_port_unknown': 'errorClusterPortUnknown',
  'runtime_config.agent_features_pending': 'errorRuntimeConfigAgentFeaturesPending',
  // A Load or benchmark of a cluster head (the model list's load_refusal
  // cluster_head_unsupported answers under this code too).
  'runtime.cluster_head_unsupported': 'errorClusterHeadUnsupported',
  // The watchdog stopped a formed head because it lost a member (the cluster
  // status names the member's position).
  'runtime.cluster_member_lost': 'errorClusterMemberLost',
  'runtime.cluster_head_crashed': 'errorClusterHeadCrashed',
  // The member usage reset of a server that is no member of the head (404).
  'runtime_spec.cluster_member_not_found': 'errorClusterMemberNotFound',
  'runtime.device_backend_mismatch': 'errorRuntimeDeviceBackendMismatch',
  'runtime.gpu_vendor_backend_mismatch': 'errorRuntimeGPUVendorBackendMismatch',
  'runtime.vulkan_mapping_unavailable': 'errorRuntimeVulkanMappingUnavailable',
  'runtime.vulkan_visible_devices_required': 'errorRuntimeVulkanVisibleDevicesRequired',
  'runtime_spec.gpu_vendor_backend_mismatch': 'errorGPUVendorBackendMismatch',
  'runtime_spec.vulkan_visible_devices_required': 'errorVulkanVisibleDevicesRequired',
  'runtime_spec.gpu_vendor_invalid': 'errorGPUVendorInvalid',
  'runtime_spec.gpu_vendor_unsupported': 'errorGPUVendorUnsupported',
  'runtime_spec.cluster_member_ambiguous': 'errorClusterMemberAmbiguous',
  'runtime.rpc_device_count_mismatch': 'errorRuntimeRpcDeviceCountMismatch',
  'runtime.rpc_unsupported_build': 'errorRuntimeRpcUnsupportedBuild',
  'runtime.cluster_version_mismatch': 'errorRuntimeClusterVersionMismatch',
  'runtime.cluster_member_unreachable': 'errorRuntimeClusterMemberUnreachable',
  'runtime.bind_mismatch': 'errorRuntimeBindMismatch',
  'runtime.cluster_not_ready': 'errorRuntimeClusterNotReady',
  'runtime.instance_busy': 'errorRuntimeInstanceBusy',
  'runtime.cache_purge_failed': 'errorRuntimeCachePurgeFailed',
  'limit.validation_failed': 'errorLimitValidationFailed',
  'limit.user_not_found': 'errorLimitUserNotFound',
  'group.not_found': 'errorGroupNotFound',
  'group.name_conflict': 'errorGroupNameConflict',
  'group.name_invalid': 'errorGroupNameInvalid',
  'group.parent_invalid': 'errorGroupParentInvalid',
  'group.tier_invalid': 'errorGroupTierInvalid',
  'group.member_not_visible': 'errorGroupMemberNotVisible',
  'group.not_parent_member': 'errorGroupNotParentMember',
  'group.candidate_invalid': 'errorGroupCandidateInvalid',
  'group.forbidden': 'errorGroupForbidden',
  'user.no_system_group': 'errorUserNoSystemGroup',
  'user.system_group_required': 'errorUserSystemGroupRequired',
  'user.system_group_invalid': 'errorUserSystemGroupInvalid',
  'project.not_found': 'errorProjectNotFound',
  'project.name_conflict': 'errorProjectNameConflict',
  'project.transfer_not_member': 'errorProjectTransferNotMember',
  'project.member_not_visible': 'errorProjectMemberNotVisible',
  'project.group_not_visible': 'errorProjectGroupNotVisible',
  'project.forbidden': 'errorProjectForbidden',
  'project.coupled': 'errorProjectCoupled',
  'project.couple_group_invalid': 'errorProjectCoupleGroupInvalid',
  'project.couple_ambiguous': 'errorProjectCoupleAmbiguous',
  'resource_group.provision_target_invalid': 'errorResourceGroupProvisionTargetInvalid',
  'resource_group.storage_provision_forbidden': 'errorResourceGroupStorageProvisionForbidden',
  // Vendor accounts ("Anbieter"): the codes of writePortalVendorAccountError's
  // errRow table (gateway/portal_vendor_account_endpoints.go), read verbatim
  // from the Go sentinels in portal/service.go. The 500 *_failed fallbacks of
  // the CRUD handlers (vendor_account.list_failed, ...) are left unmapped on
  // purpose: they carry the server's own message, like every other *_failed
  // fallback. vendor_account.connect_failed and vendor_account.check_failed
  // (the connection test's fallback) are the exceptions: their server message is
  // only a generic English "vendor account request failed", and both are steps a
  // user acts on, so they get a localized label.
  'vendor_account.not_found': 'errorVendorAccountNotFound',
  'vendor_account.name_required': 'errorVendorAccountNameRequired',
  'vendor_account.vendor_invalid': 'errorVendorAccountVendorInvalid',
  'vendor_account.auth_type_invalid': 'errorVendorAccountAuthTypeInvalid',
  'vendor_account.status_invalid': 'errorVendorAccountStatusInvalid',
  'vendor_account.forbidden': 'errorVendorAccountForbidden',
  'vendor_price.invalid': 'errorVendorPriceInvalid',
  'vendor_limit.invalid': 'errorVendorLimitInvalid',
  'vendor_cost.invalid_query': 'errorVendorCostInvalidQuery',
  'vendor_account.api_key_not_allowed': 'errorVendorAccountApiKeyNotAllowed',
  'vendor_account.api_key_invalid': 'errorVendorAccountApiKeyInvalid',
  'vendor_account.api_key_key_required': 'errorVendorAccountApiKeyKeyRequired',
  // A model prefix outside [A-Za-z0-9._~:/@+-], over 64 characters or holding
  // ".." (400, on create and update; the portal validates the same shape before
  // it sends, so this is the backstop for a stale build).
  'vendor_account.model_prefix_invalid': 'errorVendorAccountModelPrefixInvalid',
  // A configurable-root account's base URL (400, on create only -- it is
  // immutable): missing for a Custom account, or not an https URL without
  // credentials, query and fragment (the portal validates the same shape before
  // it sends, so `invalid` is the backstop for a stale build).
  'vendor_account.base_url_required': 'errorVendorAccountBaseUrlRequired',
  'vendor_account.base_url_invalid': 'errorVendorAccountBaseUrlInvalid',
  // Subscription connect (token import, code-paste and device code): the sentinels of
  // portal/service_vendor_connect.go, wired in the same errRow table. A vendor
  // refusal of the code is a 400 (connect_rejected), never a 401 -- the portal
  // treats a 401 from this API as an expired session.
  'vendor_account.not_subscription': 'errorVendorAccountNotSubscription',
  'vendor_account.connect_token_required': 'errorVendorAccountConnectTokenRequired',
  'vendor_account.connect_code_required': 'errorVendorAccountConnectCodeRequired',
  'vendor_account.connect_state': 'errorVendorAccountConnectState',
  'vendor_account.connect_rejected': 'errorVendorAccountConnectRejected',
  // A token import the vendor definitively rejected (400; nothing was stored). The
  // import probes the token once before it stores anything.
  'vendor_account.connect_invalid_credentials': 'errorVendorAccountConnectInvalidCredentials',
  'vendor_account.connect_upstream_failed': 'errorVendorAccountConnectUpstream',
  'vendor_account.connect_key_required': 'errorVendorAccountConnectKeyRequired',
  'vendor_account.connect_failed': 'errorVendorAccountConnectFailed',
  'vendor_account.check_failed': 'errorVendorAccountCheckFailed',
  // The "refresh models" action's 500 fallback: like check_failed, its server
  // message is only the generic English "vendor account request failed".
  'vendor_account.refresh_failed': 'errorVendorAccountRefreshFailed',
  // The "refresh usage" action's 500 fallback (explicit button and the on-view
  // call): its server message is likewise only the generic English sentence.
  'vendor_account.usage_refresh_failed': 'errorVendorAccountUsageRefreshFailed',
  // The connection test and the models refresh could not open the stored
  // credential (a lost encryption key, a corrupt blob): a 409, never a 401 (the
  // portal reads a 401 as an expired session). The label is about READING it --
  // the write path's api_key_key_required talks about storing a key, which is
  // wrong for a check, a refresh and for a subscription.
  'vendor_account.credential_unreadable': 'errorVendorAccountCredentialUnreadable',
  // The OpenAI-only device-code connect's two own refusals (both 400s), wired in
  // the same errRow table. Its poll loop also meets connect_rejected and
  // connect_upstream_failed above: the latter is transient (keep polling).
  'vendor_account.device_not_supported': 'errorVendorAccountDeviceNotSupported',
  'vendor_account.device_connect_state': 'errorVendorAccountDeviceConnectState',
  // Vendor account groups (portal_vendor_group_endpoints.go).
  'vendor_account_group.not_found': 'errorVendorAccountGroupNotFound',
  'vendor_account_group.name_required': 'errorVendorAccountGroupNameRequired',
  'vendor_account_group.vendor_invalid': 'errorVendorAccountGroupVendorInvalid',
  'vendor_account_group.model_prefix_invalid': 'errorVendorAccountGroupModelPrefixInvalid',
  'vendor_account_group.status_invalid': 'errorVendorAccountGroupStatusInvalid',
  'vendor_account_group.threshold_invalid': 'errorVendorAccountGroupThresholdInvalid',
  'vendor_account_group.member_vendor_mismatch': 'errorVendorAccountGroupMemberVendorMismatch',
  'vendor_account_group.member_unreachable': 'errorVendorAccountGroupMemberUnreachable',
  'vendor_account_group.member_duplicate': 'errorVendorAccountGroupMemberDuplicate',
  'vendor_account_group.prefix_conflict': 'errorVendorAccountGroupPrefixConflict',
  'vendor_account_group.forbidden': 'errorVendorAccountGroupForbidden',
  // The master flag is off (writePortalVendorAccountError's 409 row). Mapped
  // although the portal hides the area in that state: a stale tab or a flag
  // flipped mid-session still reaches it.
  'vendor_accounts.module_disabled': 'errorVendorAccountsModuleDisabled',
  // The vendor_subscriptions_enabled switch is off: creating or connecting a
  // subscription account is refused (same 409 row table; api_key accounts never
  // are). Mapped for the same stale-tab reason as the master flag.
  'vendor_accounts.subscriptions_disabled': 'errorVendorSubscriptionsDisabled',
  // Sharing (#183): the share-level and management-group endpoints' 409s (the
  // master sharing switch, and the narrower subscription-sharing one) and 400s,
  // from the same errRow table. Mapped because the portal does not read the
  // sharing switches: an admin who raises with sharing off meets the 409 here.
  // vendor_account.share_level_invalid is left unmapped: the portal only ever
  // sends none, shared or full.
  'vendor_accounts.sharing_disabled': 'errorVendorAccountsSharingDisabled',
  'vendor_accounts.subscription_sharing_disabled': 'errorVendorSubscriptionSharingDisabled',
  'vendor_account.share_level_unchanged': 'errorVendorAccountShareLevelUnchanged',
  'vendor_account.subscription_share_capped': 'errorVendorAccountSubscriptionShareCapped',
  'vendor_account.admin_group_required': 'errorVendorAccountAdminGroupRequired',
  'vendor_account.admin_group_invalid': 'errorVendorAccountAdminGroupInvalid',
  'vendor_account.admin_group_parent_mismatch': 'errorVendorAccountAdminGroupParentMismatch',
  'vendor_account.root_mismatch': 'errorVendorAccountRootMismatch',
  'vendor_account.not_shared': 'errorVendorAccountNotShared',
  // The resource-group link of a shared account, from both sides (the owner's
  // self-service join and the group manager's add): the account's containment root
  // is not the group's. Mapped although both pickers pre-filter by root, because a
  // stale list or a root fixed in between still reaches it.
  'resource_group.vendor_account_system_group_mismatch':
    'errorResourceGroupVendorAccountSystemGroupMismatch',
  // System settings: a Codex client_version the OpenAI model discovery would
  // send that is not version-shaped (400). The portal checks the same shape
  // inline, so this is the backstop.
  'system.vendor_openai_codex_client_version_invalid':
    'errorSystemVendorOpenAICodexClientVersionInvalid',
  'system.price_overrides_invalid': 'errorSystemPriceOverridesInvalid',
  // The price-list routes (writePriceListError in gateway/price_list_endpoints.go),
  // including the strict price browser route's two 500s: the generic failure and
  // stored overrides that no longer parse.
  'price_list.invalid': 'errorPriceListInvalid',
  'price_list.too_large': 'errorPriceListTooLarge',
  'price_list.fetch_failed': 'errorPriceListFetchFailed',
  'price_list.unavailable': 'errorPriceListUnavailable',
  'price_list.failed': 'errorPriceListFailed',
  'price_list.overrides_unreadable': 'errorPriceListOverridesUnreadable',
  'system.pricing_source_url_invalid': 'errorSystemPricingSourceUrlInvalid',
  // The plaintext gate's two arming-precondition refusals. Both are mapped, not
  // just the newer one: an operator seeing one translated and its sibling in raw
  // English would read the pair as inconsistent.
  'certificate.edge_https_not_observed': 'errorCertificateEdgeHttpsNotObserved',
  'certificate.edge_arm_requires_https': 'errorCertificateEdgeArmRequiresHttps',
  'server_override.forbidden': 'errorServerOverrideForbidden',
  'server_override.server_unavailable': 'errorServerOverrideServerUnavailable',
  'server_override.model_unavailable': 'errorServerOverrideModelUnavailable',
  'request.failed': 'errorRequestFailed',
  'request.invalid_response': 'errorRequestFailed',
  'request.body_too_large': 'errorRequestBodyTooLarge',
  // Portal chat image generation (task 8): the chat run lifecycle's own
  // codes (chat_runs.go / chat_runs_images.go), the mapping capability-form
  // refusal reachable from the operator form this feature added
  // (portal_mapping_endpoints.go), and the four images.* codes -- previously
  // reachable only from a direct API client -- now reachable from a chat run
  // too (images_handler.go, relayed verbatim by upstreamErrorCode).
  'portal.chat_too_large': 'errorChatTooLarge',
  // The 404 every chat endpoint answers for a chat that is gone
  // (portal.ErrChatNotFound / store.ErrNotFound, mapped in error_map.go,
  // portal_chat_endpoints.go and chat_run_endpoints.go). Older than this
  // feature, but it is the FOURTEENTH code of this group and the only one
  // the block above left out, so a stale tab acting on a chat deleted
  // elsewhere was the one chat failure that reached the toast as its raw
  // wire code plus untranslated English. Every writer can raise it: save,
  // send, rename and delete.
  'portal.chat_not_found': 'errorChatNotFound',
  'portal.chat_run_active': 'errorChatRunActive',
  'portal.chat_run_limit': 'errorChatRunLimit',
  'mapping.capability_reserved': 'errorMappingCapabilityReserved',
  'mapping.reasoning_unsupported_kind': 'errorMappingReasoningUnsupportedKind',
  // A metric edit the gateway cannot store (portal.ErrMappingMetricInvalid,
  // portal_mapping_endpoints.go): a negative text metric and, since #340, an
  // invalid audio metric -- a negative value, or a real-time concurrency
  // without one of the three limits it is measured with. Both share this code.
  'mapping.metric_invalid': 'errorMappingMetricInvalid',
  'gateway.chat_run_timeout': 'errorChatRunTimeout',
  'gateway.chat_run_image_dispatch_failed': 'errorChatRunImageDispatchFailed',
  'gateway.chat_run_no_image': 'errorChatRunNoImage',
  'gateway.chat_run_image_format_unknown': 'errorChatRunImageFormatUnknown',
  'gateway.chat_run_image_response_unreadable': 'errorChatRunImageResponseUnreadable',
  // An image EDIT turn (ADR-043 R1) whose source the executor cannot read as an
  // image: failed before anything was sent (imageRunSourceUnreadableMessage).
  'gateway.chat_run_image_source_unreadable': 'errorChatRunImageSourceUnreadable',
  // ...and one whose source is a readable image of a type the edit route does not
  // read (png and jpeg only: a webp result of a thread that generates webp, or an
  // older upload): refused before anything was sent (imageRunSourceUnsupportedMessage).
  'gateway.chat_run_image_source_unsupported': 'errorChatRunImageSourceUnsupported',
  'gateway.chat_run_commit_failed': 'errorChatRunCommitFailed',
  // A commit that did not return within chatRunCommitTimeout (#279; chat_runs.go,
  // commitFailureCode): the store is slow or wedged and the turn may or may not have
  // landed, so it gets its own label instead of the generic "try again" one above.
  'gateway.chat_run_commit_timeout': 'errorChatRunCommitTimeout',
  // Portal chat speech (#248): a speech run's own terminal codes
  // (chat_runs_audio.go) and the speech.* codes of POST /v1/audio/speech, which the
  // run relays verbatim through upstreamErrorCode (speech_handler.go). Mapped to
  // their own speech-worded labels rather than the image ones, which talk about
  // images. speech.model_required is left out on purpose, as is its images twin: a
  // run always sends the thread's pinned model.
  'gateway.chat_run_speech_dispatch_failed': 'errorChatRunSpeechDispatchFailed',
  'gateway.chat_run_no_audio': 'errorChatRunNoAudio',
  'gateway.chat_run_speech_response_unreadable': 'errorChatRunSpeechResponseUnreadable',
  'gateway.chat_run_speech_reserved_field': 'errorChatRunSpeechReservedField',
  // The synthesized audio is longer than the total a turn may store (#279;
  // speechRunAudioTooLargeMessage, chat_runs_audio.go). Nothing is committed and a
  // retry of the same text meets the same cap, so its label says what to change
  // rather than offering a plain retry.
  'gateway.chat_run_audio_too_large': 'errorChatRunAudioTooLarge',
  'speech.input_required': 'errorSpeechInputRequired',
  'speech.response_format_unsupported': 'errorSpeechResponseFormatUnsupported',
  'speech.stream_unsupported': 'errorSpeechStreamUnsupported',
  'speech.upstream_error': 'errorSpeechUpstreamError',
  // Portal chat transcription (#249): a transcription run's own terminal codes
  // (chat_runs_transcription.go) and the transcription.* codes of POST
  // /v1/audio/transcriptions, which the run relays verbatim through upstreamErrorCode
  // (transcription_handler.go). Mapped to their own transcription-worded labels rather
  // than the speech or image ones, which talk about generated audio or images. As for
  // speech, transcription.model_required is left out on purpose (a run always sends the
  // thread's pinned model); so is transcription.invalid, a structurally broken form,
  // the twin of the image edit's unmapped request.invalid (the run builds its own form).
  // transcription.unavailable is the 404 of a target agent that has not declared
  // multipart_proxy, the twin of images.edit_unavailable below.
  'gateway.chat_run_transcription_dispatch_failed': 'errorChatRunTranscriptionDispatchFailed',
  'gateway.chat_run_transcription_source_unreadable': 'errorChatRunTranscriptionSourceUnreadable',
  'gateway.chat_run_transcription_response_unreadable':
    'errorChatRunTranscriptionResponseUnreadable',
  'gateway.chat_run_transcription_no_transcript': 'errorChatRunNoTranscript',
  'gateway.chat_run_transcription_reserved_field': 'errorChatRunTranscriptionReservedField',
  'transcription.file_required': 'errorTranscriptionFileRequired',
  'transcription.response_format_unsupported': 'errorTranscriptionResponseFormatUnsupported',
  'transcription.stream_unsupported': 'errorTranscriptionStreamUnsupported',
  'transcription.unavailable': 'errorTranscriptionUnavailable',
  'transcription.upstream_error': 'errorTranscriptionUpstreamError',
  'images.prompt_required': 'errorImagesPromptRequired',
  'images.stream_unsupported': 'errorImagesStreamUnsupported',
  'images.response_format_unsupported': 'errorImagesResponseFormatUnsupported',
  'images.upstream_error': 'errorImagesUpstreamError',
  // POST /v1/images/edits, which a portal run reaches over loopback when its turn
  // carries a source image: no image part (images.image_required), and a target
  // agent that has not declared multipart_proxy (images.edit_unavailable, a 404 --
  // an agent older than 0.9.0, or one that has not reported since a gateway
  // restart). The two refusals only a mask causes (the portal's mask upload,
  // convertImageEditMask): a mask that does not fit its source (images.mask_invalid)
  // and a format that cannot be read (images.edit_unsupported_format).
  'images.image_required': 'errorImagesImageRequired',
  'images.edit_unavailable': 'errorImagesEditUnavailable',
  'images.mask_invalid': 'errorImagesMaskInvalid',
  'images.edit_unsupported_format': 'errorImagesEditUnsupportedFormat',
  // Chat binary payload store (#124): refusals at run start. The first three
  // are rows in error_map.go for portal.ErrChatBlobTypeUnsupported /
  // ErrChatBlobTooLarge / ErrChatBlobNotOwned (an uploaded or edited image is
  // not png/jpeg/webp/gif, exceeds the per-image cap, or an edited_history
  // entry names an image this chat does not own); the last is
  // portal.ErrChatRunHistoryTooLarge (the run's resolved image history exceeds
  // its bound). All four are 400s, so they reach the toast through
  // formatPortalError, not as raw English.
  'images.blob_type_unsupported': 'errorImagesBlobTypeUnsupported',
  'images.blob_too_large': 'errorImagesBlobTooLarge',
  'images.blob_not_owned': 'errorImagesBlobNotOwned',
  'portal.chat_run_history_too_large': 'errorChatRunHistoryTooLarge',
  // Task 8 fix round, finding 1: keeping the non-200 body (above) made the
  // TEXT path's own upstream codes reach the chat toast for the first time
  // too -- completionErrorResponse/completionErrorCode's nine codes
  // (inference_complete.go), none of which were mapped, so a run that failed
  // because no host was healthy started showing the literal string
  // "routing.no_healthy_host" where it used to show "upstream status 503
  // Service Unavailable". Same defect class as the images.* codes above, one
  // hop over. model.not_allowed is the odd one out (inference_handlers.go's
  // writeModelNotAllowed, not completionErrorResponse), but reaches the same
  // loopback hop the same way.
  'routing.no_healthy_host': 'errorRoutingNoHealthyHost',
  'routing.no_model_route': 'errorRoutingNoModelRoute',
  'routing.model_not_capable': 'errorRoutingModelNotCapable',
  'routing.admission_queue_full': 'errorRoutingAdmissionQueueFull',
  'routing.admission_queue_timeout': 'errorRoutingAdmissionQueueTimeout',
  'provider.unavailable': 'errorProviderUnavailable',
  'provider.timeout': 'errorProviderTimeout',
  'provider.invalid_response': 'errorProviderInvalidResponse',
  'model.not_allowed': 'errorModelNotAllowed',
};

/**
 * The cluster refusals whose message the gateway builds from the server, spec
 * or binary at fault (clusterErrDetail and rpcMemberInUseMessage in
 * internal/gateway). The label says what is wrong; the message, appended in
 * parentheses, says where -- a head with several members is otherwise
 * refused without naming the one at fault. A refusal about a member the
 * caller may not see carries the gateway's generic English text instead.
 */
const clusterDetailCodes: ReadonlySet<string> = new Set([
  'runtime_spec.cluster_member_spec_taken',
  'runtime_spec.cluster_member_spec_disabled',
  'runtime_spec.cluster_member_rpc_disabled',
  'runtime_spec.cluster_member_no_matching_binary',
  'runtime_spec.cluster_head_binary_version_unknown',
  'runtime_spec.cluster_version_mismatch',
  'runtime_spec.cluster_mesh_unavailable',
  'runtime_spec.cluster_lan_address_required',
  'runtime_spec.cluster_member_budget_required',
  'runtime_spec.cluster_tensor_split_required',
  'runtime.cluster_member_in_use',
  // The price-list load's diagnosis: the fetch's HTTP status or transport
  // error, the parse error of a body that is no price list.
  'price_list.fetch_failed',
  'price_list.invalid',
  // The mirror's validation refusals: the message names the field, the
  // prefill entry or the reference at fault (mirrorDetailRow).
  'mirror.config_invalid',
  'mirror.name_invalid',
  'mirror.type_unknown',
  'mirror.profile_conflict',
  'mirror.profile_primary',
  'mirror.profile_target_invalid',
]);

export function formatPortalError(err: unknown, t: Translation): string {
  if (err instanceof PortalApiError) {
    if (err.code === 'runtime.agent_feature_missing' && err.feature) {
      return `${err.code}: ${t.errorRuntimeAgentFeatureMissingNamed(err.feature)}`;
    }
    const labelKey = errorLabelByCode[err.code];
    if (!labelKey) return `${err.code}: ${err.message}`;
    const detail = clusterDetailCodes.has(err.code) && err.message ? ` (${err.message})` : '';
    return `${err.code}: ${t[labelKey]}${detail}`;
  }
  return err instanceof Error ? err.message : String(err);
}

/**
 * Maps a chat run's terminal error CODE (the SSE `done`/`snapshot` event's
 * `error` field -- see useChatRuns.ts) to a localized, user-facing message.
 *
 * Unlike `formatPortalError`, a run carries no separate raw server message to
 * fall back to: the code itself is the only signal (runTimedOutMessage,
 * ErrChatTooLarge.Error(), ...). So an unmapped code -- forward
 * compatibility with a future backend, or simply a gap in this map -- must
 * degrade to the bare code rather than to nothing, exactly like the run-error
 * toast read before any of errorLabelByCode's chat-run entries existed.
 */
export function formatChatRunErrorCode(code: string, t: Translation): string {
  const labelKey = errorLabelByCode[code];
  return labelKey ? t[labelKey] : code;
}

/**
 * Render a measured metric for a list cell: a fixed number of decimals so the
 * column reads as one scale, and the em-dash placeholder when the metric was
 * never measured (the backend reports that as 0).
 *
 * The fixed decimals also make the cell text sortable as a number — see
 * `ListTable`'s `numeric` columns, which parse this string back.
 */
export function formatMetric(
  value: number | null | undefined,
  decimals: number,
  placeholder = '—',
): string {
  if (!value) {
    return placeholder;
  }
  return value.toFixed(decimals);
}

/**
 * Read a metric the operator typed into a free-text numeric field: a
 * non-negative number, and 0 for a blank, invalid or negative entry -- for
 * the metrics read through here, 0 is how the backend stores "not measured".
 * Not for an audio ramp's real-time concurrency, where 0 beside its limit is
 * a result ("not real-time"); shared/audioMetrics.ts reads that count itself.
 */
export function parseMetricInput(text: string): number {
  const n = Number(text.trim());
  return text.trim() === '' || Number.isNaN(n) || n < 0 ? 0 : n;
}

export function formatDate(value: string | null | undefined, fallback: string): string {
  if (!value) {
    return fallback;
  }
  const parsed = new Date(value);
  if (Number.isNaN(parsed.getTime())) {
    return fallback;
  }
  return parsed.toLocaleString();
}

// Advisory cluster warning codes (RuntimeSpec.cluster_warnings): they never
// refuse a save, so they are not wire error codes and live in their own map.
export const clusterWarningLabelByCode: Partial<Record<string, MessageKey>> = {
  cluster_rpc_devices_not_first: 'clusterWarnRpcDevicesNotFirst',
  cluster_mmdev_missing: 'clusterWarnMmdevMissing',
  cluster_cpu_member_without_tensor_split: 'clusterWarnCpuMemberWithoutTensorSplit',
  cluster_member_shared_host_without_estimate: 'clusterWarnSharedHostWithoutEstimate',
  cluster_member_budget_below_device: 'clusterWarnBudgetBelowDevice',
  cluster_member_gpu_overlap: 'clusterWarnGpuOverlap',
  cluster_relay_mesh_deny_by_default_off: 'clusterWarnRelayMeshDenyOff',
  cluster_member_version_unknown: 'clusterWarnMemberVersionUnknown',
};
