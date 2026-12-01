{
  description = "funcontrol — config-driven hwmon PWM fan controller that survives S3 resume";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-26.05";

  outputs =
    { self, nixpkgs }:
    let
      systems = [ "x86_64-linux" "aarch64-linux" ];
      forAll = f: nixpkgs.lib.genAttrs systems f;
    in
    {
      packages = forAll (
        system:
        let
          pkgs = import nixpkgs { inherit system; };
        in
        rec {
          funcontrol = pkgs.buildGoModule {
            pname = "funcontrol";
            version = "0.1.0";
            src = self;
            # single dep (gopkg.in/yaml.v3); hash filled after first build
            vendorHash = "sha256-g+yaVIx4jxpAQ/+WrGKxhVeliYx7nLQe/zsGpxV4Fn4=";
            ldflags = [
              "-s"
              "-w"
              "-X main.version=0.1.0"
            ];
            # integration test needs root + real hwmon; unit tests only
            checkFlags = [ ];
          };
          default = funcontrol;
        }
      );

      overlays.default = final: prev: {
        funcontrol = self.packages.${final.system}.funcontrol;
      };

      nixosModules.default =
        { config, lib, pkgs, ... }:
        let
          cfg = config.services.funcontrol;
        in
        {
          options.services.funcontrol = {
            enable = lib.mkEnableOption "funcontrol hwmon fan controller";

            package = lib.mkOption {
              type = lib.types.package;
              default = self.packages.${pkgs.system}.funcontrol;
              description = "funcontrol derivation";
            };

            settings = lib.mkOption {
              type = lib.types.attrsOf lib.types.anything;
              default = { };
              description = "Config rendered to YAML; schema: see example/config.yaml";
            };

            configFile = lib.mkOption {
              type = lib.types.nullOr lib.types.path;
              default = null;
              description = "Alternative: path to a complete YAML config. Overrides settings.";
            };
          };

          config = lib.mkIf cfg.enable {
            environment.etc."funcontrol/config.yaml" =
              if cfg.configFile != null then
                { source = cfg.configFile; }
              else
                {
                  text = lib.generators.toYAML { } cfg.settings;
                };

            systemd.services.funcontrol = {
              description = "funcontrol — config-driven hwmon PWM fan controller";
              wantedBy = [ "multi-user.target" ];
              after = [ "multi-user.target" ];
              # survive suspend/resume: NOT stopped/restarted on sleep
              unitConfig = {
                StartLimitIntervalSec = 0;
                IgnoreOnIsolate = true;
              };
              serviceConfig = {
                Type = "simple";
                ExecStart = "${cfg.package}/bin/funcontrol -config /etc/funcontrol/config.yaml";
                Restart = "on-failure";
                RestartSec = "3s";
                RuntimeDirectory = "funcontrol";
                StateDirectory = "funcontrol";
              };
            };
          };
        };
    };
}
