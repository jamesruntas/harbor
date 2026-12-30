; Harbor Installer — Inno Setup 6
; Produces a single HarborSetup.exe that installs harbor.exe + server.exe + tools

[Setup]
AppName=Harbor
AppVersion=0.1.0
AppPublisher=Harbor
AppPublisherURL=https://github.com/your-org/harbor
DefaultDirName={autopf}\Harbor
DefaultGroupName=Harbor
DisableProgramGroupPage=yes
OutputDir=installer
OutputBaseFilename=HarborSetup
Compression=lzma2
SolidCompression=yes
WizardStyle=modern
; Admin required — server binds a port and we add a firewall rule
PrivilegesRequired=admin
ArchitecturesInstallIn64BitMode=x64compatible
; Minimum Windows 10
MinVersion=10.0

[Languages]
Name: "english"; MessagesFile: "compiler:Default.isl"

[Tasks]
Name: "desktopicon"; Description: "Create a &desktop shortcut"; GroupDescription: "Additional icons:"; Flags: unchecked
Name: "startupitem"; Description: "Start Harbor &automatically when Windows starts"; GroupDescription: "Startup:"; Flags: unchecked

[Files]
; Wails UI binary
Source: "build\bin\harbor.exe"; DestDir: "{app}"; Flags: ignoreversion

; Go server binary
Source: "server\server.exe"; DestDir: "{app}"; Flags: ignoreversion

; Bundled tools
Source: "tools\exiftool.exe"; DestDir: "{app}\tools"; Flags: ignoreversion
Source: "tools\exiftool_files\*"; DestDir: "{app}\tools\exiftool_files"; Flags: ignoreversion recursesubdirs
Source: "tools\ffmpeg.exe";   DestDir: "{app}\tools"; Flags: ignoreversion

[Icons]
; Start Menu
Name: "{group}\Harbor";           Filename: "{app}\harbor.exe"; Comment: "Harbor Media Server"
Name: "{group}\Uninstall Harbor"; Filename: "{uninstallexe}"

; Desktop (optional task)
Name: "{userdesktop}\Harbor"; Filename: "{app}\harbor.exe"; Tasks: desktopicon

; Windows startup (optional task)
Name: "{userstartup}\Harbor"; Filename: "{app}\harbor.exe"; Tasks: startupitem

[Run]
; Add Windows Firewall inbound rule so LAN devices (iOS app) can reach the server
Filename: "netsh"; \
  Parameters: "advfirewall firewall add rule name=""Harbor"" dir=in action=allow protocol=TCP localport=4242"; \
  Flags: runhidden waituntilterminated; \
  StatusMsg: "Configuring Windows Firewall..."

; Launch Harbor after install (optional, user can uncheck)
Filename: "{app}\harbor.exe"; \
  Description: "Launch Harbor"; \
  Flags: nowait postinstall skipifsilent

[UninstallRun]
; Remove the firewall rule on uninstall
Filename: "netsh"; \
  Parameters: "advfirewall firewall delete rule name=""Harbor"""; \
  Flags: runhidden waituntilterminated
