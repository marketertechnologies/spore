# Phone alerts (docs/alerts.md): a one-minute pass of `spore presence
# notify` as the fleet user. A systemd-user unit, so it runs outside the
# Claude Code sandbox and can read its settings and the login.
{ config, lib, ... }:

let
  cfg = config.services.spore-fleet;
  unit = "spore-presence-notify";
in
{
  options.services.spore-fleet.presence.notify.enable = lib.mkEnableOption ''
    phone alerts: a timer running `spore presence notify` every minute.
    It sends nothing until ~/.config/spore/presence/notify.toml exists'';

  config = lib.mkIf (cfg.enable && cfg.presence.notify.enable) {
    home-manager.users.${cfg.user}.systemd.user = {
      services.${unit} = {
        Unit.Description = "spore phone alerts, one pass";
        Service = {
          Type = "oneshot";
          TimeoutStartSec = "5min";
          ExecStart = "${cfg.package}/bin/spore presence notify";
          # agentPath carries `claude`, for the login state.
          Environment = lib.mapAttrsToList (n: v: "${n}=${v}")
            ({ PATH = cfg.agentPath; } // cfg.extraEnv);
          NoNewPrivileges = true;
        };
      };
      timers.${unit} = {
        Unit.Description = "Periodic spore phone alerts";
        Timer = {
          OnBootSec = "1min";
          OnUnitInactiveSec = "1min";
          AccuracySec = "5s";
          Unit = "${unit}.service";
        };
        Install.WantedBy = [ "timers.target" ];
      };
    };
  };
}
