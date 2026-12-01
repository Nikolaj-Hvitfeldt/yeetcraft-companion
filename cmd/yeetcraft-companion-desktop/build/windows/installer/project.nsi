Unicode true

####
## Yeetcraft Companion installer (NSIS, built by `wails build -nsis`).
##
## Customised from the Wails v2 template:
##   * Per-user install (no administrator rights, no UAC prompt) into
##     %LOCALAPPDATA%\Programs\Yeetcraft Companion. No directory page, and
##     uninstall deletes only the files it installed (never RMDir /r).
##   * A running companion is asked to quit cleanly (`--quit`) before files
##     are replaced or removed; closing its window only hides it to the tray.
##   * Data policy: the program folder is the only thing an install, upgrade,
##     or uninstall replaces. Settings, the SQLite database, and logs live in
##     %LOCALAPPDATA%\YeetcraftCompanion and the key in Windows Credential
##     Manager; upgrades never touch them. Uninstall keeps them unless the
##     user explicitly ticks "also delete my data" (silent uninstall keeps
##     them), so pending, not-yet-uploaded deaths are never lost by accident.
##
## For local debugging: run `wails build -nsis` once to generate
## wails_tools.nsh, then `makensis -DARG_WAILS_AMD64_BINARY=..\..\bin\yeetcraft-companion-desktop.exe project.nsi`.
####
# Per-user whatever the build flags say (scripts/build-desktop.ps1 also passes
# -installscope user, which defines both).
!ifndef WAILS_INSTALL_SCOPE
    !define WAILS_INSTALL_SCOPE "user"
!endif
!ifndef REQUEST_EXECUTION_LEVEL
    !define REQUEST_EXECUTION_LEVEL "user"
!endif
!define UNINST_KEY_NAME "YeetcraftCompanion"
!define DATA_DIR "$LOCALAPPDATA\YeetcraftCompanion"
!define CREDENTIAL_TARGET "YeetcraftCompanion/companion-api-key"

!include "wails_tools.nsh"

# The version information for this two must consist of 4 parts
VIProductVersion "${INFO_PRODUCTVERSION}.0"
VIFileVersion    "${INFO_PRODUCTVERSION}.0"

VIAddVersionKey "CompanyName"     "${INFO_COMPANYNAME}"
VIAddVersionKey "FileDescription" "${INFO_PRODUCTNAME} Installer"
VIAddVersionKey "ProductVersion"  "${INFO_PRODUCTVERSION}"
VIAddVersionKey "FileVersion"     "${INFO_PRODUCTVERSION}"
VIAddVersionKey "LegalCopyright"  "${INFO_COPYRIGHT}"
VIAddVersionKey "ProductName"     "${INFO_PRODUCTNAME}"

# Enable HiDPI support. https://nsis.sourceforge.io/Reference/ManifestDPIAware
ManifestDPIAware true

!include "MUI.nsh"
!include "LogicLib.nsh"
!include "nsDialogs.nsh"

!define MUI_ICON "..\icon.ico"
!define MUI_UNICON "..\icon.ico"
!define MUI_ABORTWARNING

!define MUI_FINISHPAGE_RUN "$INSTDIR\${PRODUCT_EXECUTABLE}"
!define MUI_FINISHPAGE_RUN_TEXT "Start ${INFO_PRODUCTNAME}"

!insertmacro MUI_PAGE_WELCOME
# No directory page: the program always goes to its own per-user folder, and
# uninstall deletes only the files it installed, so it can never empty a
# folder the user chose for something else.
!insertmacro MUI_PAGE_INSTFILES
!insertmacro MUI_PAGE_FINISH

!insertmacro MUI_UNPAGE_CONFIRM
UninstPage custom un.DataPolicyPage un.DataPolicyLeave
!insertmacro MUI_UNPAGE_INSTFILES

!insertmacro MUI_LANGUAGE "English"

Name "${INFO_PRODUCTNAME}"
OutFile "..\..\bin\${INFO_PROJECTNAME}-${ARCH}-installer.exe"
InstallDir "$LOCALAPPDATA\Programs\${INFO_PRODUCTNAME}"
ShowInstDetails show
ShowUninstDetails show

Var DeleteDataCheckbox
Var DeleteData

# Ask a running companion to quit cleanly, so its database is closed and its
# executable can be replaced.
!macro StopRunningCompanion
    ${If} ${FileExists} "$INSTDIR\${PRODUCT_EXECUTABLE}"
        DetailPrint "Asking a running ${INFO_PRODUCTNAME} to quit"
        ExecWait '"$INSTDIR\${PRODUCT_EXECUTABLE}" --quit' $0
        ${If} $0 != 0
            MessageBox MB_OK|MB_ICONSTOP "${INFO_PRODUCTNAME} is still running and did not close. Quit it from its tray icon, then run this again." /SD IDOK
            Abort
        ${EndIf}
    ${EndIf}
!macroend

Function .onInit
   !insertmacro wails.checkArchitecture
FunctionEnd

Section
    !insertmacro wails.setShellContext
    !insertmacro StopRunningCompanion

    !insertmacro wails.webview2runtime

    SetOutPath $INSTDIR

    !insertmacro wails.files

    CreateShortcut "$SMPROGRAMS\${INFO_PRODUCTNAME}.lnk" "$INSTDIR\${PRODUCT_EXECUTABLE}"
    CreateShortCut "$DESKTOP\${INFO_PRODUCTNAME}.lnk" "$INSTDIR\${PRODUCT_EXECUTABLE}"

    !insertmacro wails.writeUninstaller
SectionEnd

Function un.onInit
    StrCpy $DeleteData "0"
FunctionEnd

Function un.DataPolicyPage
    !insertmacro MUI_HEADER_TEXT "Your local data" "Choose whether to keep the companion's data on this PC."
    nsDialogs::Create 1018
    Pop $0
    ${NSD_CreateLabel} 0 0 100% 60u "${INFO_PRODUCTNAME} keeps its settings, its database of captured deaths (including any not uploaded yet), and its logs in:$\r$\n${DATA_DIR}$\r$\n$\r$\nThe companion key is stored in Windows Credential Manager. Keeping them lets a reinstall carry on where this one stopped."
    Pop $0
    ${NSD_CreateCheckbox} 0 70u 100% 12u "Also delete my local data and the stored companion key (cannot be undone)"
    Pop $DeleteDataCheckbox
    nsDialogs::Show
FunctionEnd

Function un.DataPolicyLeave
    ${NSD_GetState} $DeleteDataCheckbox $0
    ${If} $0 == ${BST_CHECKED}
        StrCpy $DeleteData "1"
    ${Else}
        StrCpy $DeleteData "0"
    ${EndIf}
FunctionEnd

Section "uninstall"
    !insertmacro wails.setShellContext
    !insertmacro StopRunningCompanion

    # Remove only what the installer put there, never the folder recursively.
    Delete "$INSTDIR\${PRODUCT_EXECUTABLE}"

    Delete "$SMPROGRAMS\${INFO_PRODUCTNAME}.lnk"
    Delete "$DESKTOP\${INFO_PRODUCTNAME}.lnk"

    ${If} $DeleteData == "1"
        DetailPrint "Deleting ${DATA_DIR}"
        RMDir /r "${DATA_DIR}"
        DetailPrint "Removing the stored companion key"
        nsExec::Exec 'cmdkey /delete:${CREDENTIAL_TARGET}'
        Pop $0
    ${Else}
        DetailPrint "Kept local data in ${DATA_DIR}"
    ${EndIf}

    !insertmacro wails.deleteUninstaller
    RMDir $INSTDIR # removed only when empty
SectionEnd
