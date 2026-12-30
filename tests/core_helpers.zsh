# Test vocabulary: the old zsh helper names, each a thin call into the Go verb that
# replaced it, so the zsh suite can drive one launch stage. Not shipped.

# The env-key lists, as the Go core holds them (profile/envkeys.go). Read once per
# suite run and passed down through the env; an empty list fails here, not later
# as a loop that checks nothing. The refusal returns from this file itself: inside
# the anonymous function it first lived in, `return 1` only left that function,
# sourcing continued, and the arrays stayed empty (#141).
_ccm_env_keys_load() {
  local n v cache
  _ccm_ensure_test_core "$_CCMORPH_ROOT" || return
  for n v in TUNING tuning PROFILE profile LAUNCH launch BACKEND backend MODEL_MAPPING mapping; do
    cache=_CCM_TEST_KEYS_$n
    [[ -n "${(P)cache:-}" ]] || export $cache="${(j: :)${(f)"$("$_CCMORPH_ROOT/libexec/ccmorph-test" --internal cli main _env_keys $v)"}}"
    [[ -n "${(P)cache:-}" ]] || { print -u2 -- "core_helpers: env-key list '$v' is empty"; return 1; }
    typeset -ga _CCMORPH_${n}_ENV
    set -A _CCMORPH_${n}_ENV ${=${(P)cache}}
  done
}
_ccm_env_keys_load || return 1
_ccm_err() { print -u2 -- "ccmorph: $1"; return 1; }

_ccm_config_store() { ( _ccm_stage_core --config-store "$1" "$2" "${3:-}" ); }

# Provisioning runs through the public path, which reads and validates the conf.
_ccm_setup_dir_unlocked() { ccmorph _env "$1" >/dev/null; }
_ccm_setup_dir() { ccmorph _env "$1" >/dev/null; }
_ccm_dir_ok() { ( _ccm_stage_core --profile-ok "$1" ); }


_ccm_listing_has_unsized() { ( _ccm_stage_core --listing-has-unsized "$1" "$2" ); }  # $1 = profile, $2 = /v1/models JSON

# The launch's own seams, one stage of `ccmorph-test --internal launch` each.
_ccm_invariant_warn() { ( _ccm_stage_core --invariant "$@" ); }
_ccm_launch_window() { ( _ccm_stage_core --launch-window "$@" ); }
_ccm_fold_settings() { ( _ccm_stage_core --fold "$@" ); }
# The launch env the old helper read from its caller's scope is passed explicitly.
_ccm_hazard_set() { ( _ccm_stage_core --hazard-set "$1" "$2" "$3" "${4:-}" -- "${penv[@]}" ); }

_ccm_gw_models_json() {  # REPLY = the profile's /v1/models listing
  REPLY=$( _ccm_stage_core --models-json "$@" )
}

_ccm_model_window() { ( _ccm_stage_core --model-window "$@" ); }
_ccm_prelaunch() { ( _ccm_stage_core --prelaunch "$@" ); }
_ccm_remove_profile_dir() { ( _ccm_stage_core --remove-profile "$@" ); }
_ccm_carry_session() { ( _ccm_stage_core --carry-session "$@" ); }
_ccm_is_claude_subcommand() { ( _ccm_stage_core --claude-subcommand "$1" ) 2>/dev/null; }
_ccm_resume_model() { REPLY=$( _ccm_stage_core --resume-model "$1" ) && [[ -n "$REPLY" ]]; }
_ccm_probe_nudge() { ( _ccm_stage_core --probe-nudge "$@" ); }
_ccm_pick_value() { ccmorph _ui pick "$@"; }
