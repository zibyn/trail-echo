package com.starsdom.trail.account

import androidx.activity.compose.BackHandler
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.ColumnScope
import androidx.compose.material3.Checkbox
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.TextButton
import androidx.compose.ui.focus.FocusRequester
import androidx.compose.ui.focus.focusRequester
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.wrapContentHeight
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.DropdownMenu
import androidx.compose.material3.DropdownMenuItem
import androidx.compose.material3.OutlinedTextField
import androidx.compose.ui.draw.clip
import androidx.compose.runtime.remember
import androidx.compose.ui.Alignment
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.semantics
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.runtime.setValue
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalUriHandler
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.text.input.PasswordVisualTransformation
import androidx.compose.ui.unit.dp
import com.starsdom.trail.R
import com.starsdom.trail.errorCode
import com.starsdom.trail.map.Switch
import com.starsdom.trail.track.ActionSheet
import com.starsdom.trail.track.SyncConsentReason
import com.starsdom.trail.track.SyncUploadScope
import com.starsdom.trail.ui.BackTitle
import com.starsdom.trail.ui.Button
import com.starsdom.trail.ui.Icon
import com.starsdom.trail.ui.OfflineStatus
import com.starsdom.trail.ui.Page
import com.starsdom.trail.ui.PageError
import com.starsdom.trail.ui.Space
import com.starsdom.trail.ui.Spinner
import com.starsdom.trail.ui.TapAgain
import com.starsdom.trail.ui.errorText
import com.starsdom.trail.ui.reasonOf
import com.zibyn.polaris.SignInStep
import com.zibyn.polaris.Terms
import com.zibyn.polaris.TwoFactorMethod
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext

/**
 * 登录 (§2.12, ux-v3 §8.6 第 5 条) by native +86 SMS through Polaris, or, logged in, 账号 (§8.6 第 7 条): the 头像,
 * 昵称 ›, the login number, 同步, 照片只在 Wi-Fi 下上传, 退出登录 and 注销账号.
 */
@Composable
fun AccountScreen(
  account: Account?,
  /** The 昵称 as last heard; null until the server has said. */
  nickname: String?,
  /** The 头像 id (null: none), and whether a change of it is on its way (§8.6 第 10 条). */
  avatar: String?,
  avatarBusy: Boolean,
  onPickAvatar: () -> Unit,
  onDropAvatar: () -> Unit,
  saveNickname: suspend (String) -> Unit,
  onNickname: (String) -> Unit,
  onBack: () -> Unit,
  /** Opened by the 队伍页: the reason given says so (C4-18). */
  forTeam: Boolean,
  signIn: PolarisSignIn,
  onLogin: (Account) -> Unit,
  /** In a team now: 退出登录 says it leaves that too (C6-43). */
  inTeam: Boolean,
  onLogout: () -> Unit,
  sync: Boolean,
  /** Sync is waiting for the user to confirm this account and the upload scope. */
  syncNeedsConsent: Boolean,
  /** When 同步 last went through (HH:mm), if ever. */
  lastSync: String?,
  onSync: (Boolean) -> Unit,
  mobilePhotos: Boolean,
  onMobilePhotos: (Boolean) -> Unit,
  deleteAccount: suspend () -> Unit,
  onDeleted: () -> Unit,
  online: Boolean,
) {
  val context = LocalContext.current
  var editing by rememberSaveable { mutableStateOf(false) }
  var deleting by rememberSaveable { mutableStateOf(false) }
  Box(Modifier.fillMaxSize()) { Page(Modifier.padding(horizontal = 16.dp)) {
    // C6-18, C6-32: 「← 登录」 / 「← 账号」.
    BackTitle(stringResource(if (account == null) R.string.login_title else R.string.account_title), onBack)
    OfflineStatus(online)
    if (account == null) return@Page LoginForm(forTeam, signIn, onLogin)
    Column(Modifier.weight(1f).verticalScroll(rememberScrollState())) {
      // C6-33: none yet opens the picker straight away; one there asks 换一张 / 不用头像.
      var menu by remember { mutableStateOf(false) }
      Box(
        Modifier.padding(vertical = Space.L).align(Alignment.CenterHorizontally).clip(CircleShape)
          .clickable(enabled = !avatarBusy, role = Role.Button) { if (avatar == null) onPickAvatar() else menu = true }
          .semantics { contentDescription = context.getString(R.string.avatar) },
        contentAlignment = Alignment.Center,
      ) {
        Avatar(nickname.orEmpty(), avatar, 72.dp)
        if (avatarBusy) Box(Modifier.size(72.dp).background(MaterialTheme.colorScheme.scrim.copy(alpha = 0.4f), CircleShape)) { Spinner(Modifier.align(Alignment.Center)) }
        DropdownMenu(menu, { menu = false }) {
          DropdownMenuItem({ Text(stringResource(R.string.avatar_change)) }, { menu = false; onPickAvatar() }, Modifier.heightIn(min = 48.dp))
          DropdownMenuItem({ Text(stringResource(R.string.avatar_drop)) }, { menu = false; onDropAvatar() }, Modifier.heightIn(min = 48.dp))
        }
      }
      ValueRow(stringResource(R.string.nickname), nickname.orEmpty(), onClick = { editing = true })
      account.maskedPhone?.let { ValueRow(stringResource(R.string.phone), it) }
      Switch(stringResource(R.string.sync), sync) { onSync(!sync) }
      if (syncNeedsConsent && !sync) Text(stringResource(R.string.sync_consent_needed), color = MaterialTheme.colorScheme.onSurfaceVariant, style = MaterialTheme.typography.labelMedium)
      if (sync && lastSync != null) Text(stringResource(R.string.last_sync, lastSync), color = MaterialTheme.colorScheme.onSurfaceVariant, style = MaterialTheme.typography.labelMedium)
      Switch(stringResource(R.string.photos_wifi_only), !mobilePhotos) { onMobilePhotos(!mobilePhotos) }
      // C6-43: 再点一次; the 后果 above it (R10).
      if (inTeam) Text(stringResource(R.string.logout_team), Modifier.padding(top = Space.L), MaterialTheme.colorScheme.onSurfaceVariant, style = MaterialTheme.typography.bodyMedium)
      TapAgain(stringResource(R.string.logout), stringResource(R.string.logout_armed), Modifier.fillMaxWidth(), color = MaterialTheme.colorScheme.primary, onConfirm = onLogout)
      // C6-46: red words at the very bottom, opening C6-47's 小抽屉.
      Text(
        stringResource(R.string.delete_account),
        Modifier.fillMaxWidth().padding(top = Space.XL).heightIn(min = 56.dp).clickable(role = Role.Button) { deleting = true }.padding(horizontal = Space.M).wrapContentHeight(),
        MaterialTheme.colorScheme.error,
      )
    }
  }
    if (editing && account != null) {
      BackHandler { editing = false }
      NicknameSheet(nickname.orEmpty(), saveNickname, { editing = false; onNickname(it) }, { editing = false }, Modifier.align(Alignment.BottomCenter))
    }
    if (deleting && account != null) {
      BackHandler { deleting = false }
      DeleteAccountSheet(deleteAccount, onDeleted, { deleting = false }, Modifier.align(Alignment.BottomCenter))
    }
  }
}

/**
 * Before sync may upload local data under a target account: say which account it is and what will go up, and let the
 * user cancel without touching local data.
 */
@Composable
fun SyncConsentSheet(account: Account, reason: SyncConsentReason, upload: SyncUploadScope, onConfirm: () -> Unit, onCancel: () -> Unit, modifier: Modifier) {
  val target = listOfNotNull(account.nickname?.takeIf { it.isNotEmpty() }, account.maskedPhone).joinToString(" · ").ifEmpty { "#${account.id}" }
  val why = when (reason) {
    SyncConsentReason.LegacyPhone -> R.string.sync_consent_reason_legacy
    SyncConsentReason.DifferentAccount -> R.string.sync_consent_reason_different
    SyncConsentReason.DeletedAccount -> R.string.sync_consent_reason_deleted
    SyncConsentReason.UnknownOwner -> R.string.sync_consent_reason_unknown
  }
  ActionSheet(stringResource(R.string.sync_consent_title), modifier, onCancel, stringResource(R.string.sync_consent_confirm), onConfirm = onConfirm) {
    Text(stringResource(R.string.sync_consent_target, target), style = MaterialTheme.typography.bodyLarge)
    Text(stringResource(why), Modifier.padding(top = Space.XS), color = MaterialTheme.colorScheme.onSurfaceVariant, style = MaterialTheme.typography.bodyMedium)
    Text(stringResource(R.string.sync_consent_scope, upload.tracks, upload.waypoints, upload.photos, upload.groups), Modifier.padding(top = Space.XS), style = MaterialTheme.typography.bodyMedium)
    Text(stringResource(R.string.sync_consent_public), Modifier.padding(top = Space.XXS), color = MaterialTheme.colorScheme.onSurfaceVariant, style = MaterialTheme.typography.bodyMedium)
  }
}

private enum class CodeKind { Login, BindPhone, TwoFactor }

/**
 * 登录 (C6-19…30): +86 before the number; terms links with consent; 获取验证码 spins, then counts down, then offers
 * 重新获取; the 6th digit of the code logs in by itself. Polaris steps follow their SignInStep; the challenge stays in
 * memory, so resending, changing the number or cancelling makes the old result unusable.
 */
@Composable
private fun ColumnScope.LoginForm(forTeam: Boolean, signIn: PolarisSignIn, onLogin: (Account) -> Unit) {
  val scope = rememberCoroutineScope()
  val context = LocalContext.current
  val uri = LocalUriHandler.current
  val codeFocus = remember { FocusRequester() }
  val passkeysAvailable = remember { signIn.passkeysAvailable() }
  var phone by rememberSaveable { mutableStateOf("") }
  var bindPhone by rememberSaveable { mutableStateOf("") }
  var code by rememberSaveable { mutableStateOf("") }
  var totp by rememberSaveable { mutableStateOf("") }
  var recovery by remember { mutableStateOf("") }
  var password by remember { mutableStateOf("") }
  var sending by remember { mutableStateOf(false) }
  var busy by remember { mutableStateOf(false) }
  var sent by rememberSaveable { mutableStateOf(false) }
  var wait by rememberSaveable { mutableIntStateOf(0) }
  var error by remember { mutableStateOf<Pair<Int, Boolean>?>(null) }
  var errorOnSend by remember { mutableStateOf(false) }
  var terms by remember { mutableStateOf<Terms?>(null) }
  var termsError by remember { mutableStateOf<String?>(null) }
  var termsTries by remember { mutableIntStateOf(0) }
  var accepted by rememberSaveable { mutableStateOf(false) }
  var state by remember { mutableStateOf<SignInState?>(null) }
  var awaiting by remember { mutableStateOf<CodeKind?>(null) }
  var twoFactorMethod by remember { mutableStateOf<TwoFactorMethod?>(null) }
  var chosen by remember { mutableStateOf<TwoFactorMethod?>(null) }
  var showRecovery by remember { mutableStateOf(false) }
  var sentPhone by remember { mutableStateOf<String?>(null) }
  var sentBindPhone by remember { mutableStateOf<String?>(null) }
  var retryAction by remember { mutableStateOf<(() -> Unit)?>(null) }

  LaunchedEffect(termsTries) {
    runCatching { withContext(Dispatchers.IO) { signIn.terms() } }
      .onSuccess { terms = it; termsError = null }
      .onFailure { termsError = it.errorCode }
  }
  LaunchedEffect(wait) { if (wait > 0) { delay(1000); wait-- } }

  fun resetChallenge() {
    state = null
    awaiting = null
    twoFactorMethod = null
    chosen = null
    code = ""
    totp = ""
    recovery = ""
    password = ""
    sent = false
    sentPhone = null
    sentBindPhone = null
    wait = 0
    error = null
    errorOnSend = false
    showRecovery = false
    retryAction = null
    scope.launch { withContext(Dispatchers.IO) { runCatching { signIn.cancel() } } }
  }

  fun fail(onSend: Boolean, e: Throwable) {
    val c = e.errorCode
    if (c == "passkey_cancelled") return
    if (c == "invalid_session") {
      // The server ended the challenge: start over, and show the failure under the phone.
      resetChallenge()
      error = loginError(c, true)
      errorOnSend = true
      return
    }
    error = loginError(c, onSend)
    errorOnSend = onSend
    if (c == "wrong_code") { code = ""; totp = ""; recovery = "" }
  }

  fun handle(result: SignInState, kind: CodeKind? = null) {
    when (result) {
      SignInState.CodeSent -> {
        awaiting = kind ?: CodeKind.Login
        if (awaiting == CodeKind.Login) sentPhone = mainlandPhone(phone)
        if (awaiting == CodeKind.BindPhone) sentBindPhone = mainlandPhone(bindPhone)
        sent = true
        wait = 60
        code = ""
        error = null
        errorOnSend = false
        codeFocus.requestFocus()
      }
      is SignInState.Step -> {
        state = result
        awaiting = null
        chosen = null
        code = ""
        totp = ""
        recovery = ""
        password = ""
        sent = false
        sentPhone = null
        sentBindPhone = null
        wait = 0
        error = null
        errorOnSend = false
        showRecovery = result.step is SignInStep.PasskeyRequired && !passkeysAvailable
      }
      is SignInState.SignedIn -> onLogin(result.account)
      is SignInState.ProvisionFailed -> {
        state = result
        awaiting = null
        error = null
      }
    }
  }

  fun runOp(onSend: Boolean, kind: CodeKind? = null, retry: (() -> Unit)? = null, block: suspend () -> SignInState) {
    if (sending || busy) return
    if (onSend) sending = true else busy = true
    error = null
    retryAction = retry
    scope.launch {
      runCatching { withContext(Dispatchers.IO) { block() } }
        .onSuccess { handle(it, kind) }
        .onFailure { fail(onSend, it) }
      sending = false
      busy = false
    }
  }

  fun phoneOrSay(): String? = mainlandPhone(phone).also {
    if (it == null) { error = R.string.reason_phone to false; errorOnSend = true }
  }

  fun startCode() {
    val p = phoneOrSay() ?: return
    val t = terms ?: return
    if (!accepted || sending || wait > 0) return
    runOp(true, CodeKind.Login, retry = { startCode() }) { signIn.sendCode(p, t.version) }
  }

  fun sendBindCode() {
    val p = mainlandPhone(bindPhone)
    if (p == null) { error = R.string.reason_phone to false; errorOnSend = true; return }
    if (sending || wait > 0) return
    runOp(true, CodeKind.BindPhone, retry = { sendBindCode() }) { signIn.sendPhoneCode(p) }
  }

  fun sendSecondFactor(method: TwoFactorMethod) {
    if (sending || wait > 0) return
    twoFactorMethod = method
    chosen = method
    runOp(true, CodeKind.TwoFactor, retry = { sendSecondFactor(method) }) { signIn.sendTwoFactorCode(method) }
  }

  fun resend() {
    if (sending || wait > 0) return
    when (awaiting) {
      CodeKind.Login -> startCode()
      CodeKind.BindPhone -> sendBindCode()
      CodeKind.TwoFactor -> twoFactorMethod?.let(::sendSecondFactor)
      null -> {}
    }
  }

  fun submitCode() {
    val c = code.filter(Char::isDigit).take(6)
    val kind = awaiting ?: return
    if (c.length < 6 || busy) return
    runOp(false, retry = { submitCode() }) {
      when (kind) {
        CodeKind.Login, CodeKind.BindPhone -> signIn.verifyCode(c)
        CodeKind.TwoFactor -> if (twoFactorMethod == TwoFactorMethod.TOTP) signIn.verifyTotp(c) else signIn.verifyCode(c)
      }
    }
  }

  fun submitTotp() {
    val v = totp.filter(Char::isDigit).take(6)
    if (v.length < 6 || busy) return
    runOp(false, retry = { submitTotp() }) { signIn.verifyTotp(v) }
  }

  fun submitRecovery() {
    val r = recovery.trim()
    if (r.isEmpty() || busy) return
    runOp(false, retry = { submitRecovery() }) { signIn.verifyRecoveryCode(r) }
  }

  fun submitPassword() {
    if (password.isEmpty() || busy) return
    runOp(false, retry = { submitPassword() }) { signIn.setPassword(password) }
  }

  fun verifyPasskey() {
    runOp(false, retry = { verifyPasskey() }) { signIn.verifyPasskey() }
  }

  @Composable fun ErrorHere(onSend: Boolean) = error?.takeIf { errorOnSend == onSend }?.let { (text, retry) ->
    PageError(stringResource(text), if (retry) retryAction else null, Modifier.padding(top = Space.XXS))
  }

  @Composable fun RecoveryEntry() {
    if (!showRecovery) {
      TextButton({ showRecovery = true }, enabled = !busy) { Text(stringResource(R.string.login_use_recovery)) }
    } else {
      OutlinedTextField(
        recovery, { recovery = it; error = null }, Modifier.fillMaxWidth().padding(top = Space.XS), singleLine = true,
        label = { Text(stringResource(R.string.login_recovery_hint)) },
      )
      OutlinedButton({ submitRecovery() }, Modifier.heightIn(min = 56.dp).padding(top = Space.XS), enabled = !busy && recovery.isNotBlank()) {
        if (busy) Spinner(Modifier.size(20.dp), strokeWidth = 2.dp) else Text(stringResource(R.string.login_recovery_submit))
      }
    }
  }

  @Composable fun TotpEntry() {
    OutlinedTextField(
      totp,
      { typed ->
        totp = typed.filter(Char::isDigit).take(6)
        if (!errorOnSend) error = null
        if (totp.length == 6) submitTotp()
      },
      Modifier.fillMaxWidth().padding(top = Space.XS), singleLine = true, enabled = !busy,
      label = { Text(stringResource(R.string.login_totp_hint)) },
      keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.NumberPassword),
    )
    OutlinedButton({ submitTotp() }, Modifier.heightIn(min = 56.dp).padding(top = Space.XS), enabled = !busy && totp.length == 6) {
      if (busy) Spinner(Modifier.size(20.dp), strokeWidth = 2.dp) else Text(stringResource(R.string.login_totp_submit))
    }
  }

  @Composable fun CodeEntry() {
    OutlinedTextField(
      code,
      { typed ->
        code = typed.filter(Char::isDigit).take(6)
        if (!errorOnSend) error = null
        // C6-23: the 6th digit logs in; short of it, nothing to press (#149).
        if (code.length == 6) submitCode()
      },
      Modifier.fillMaxWidth().padding(top = Space.XS).focusRequester(codeFocus), singleLine = true, enabled = !busy,
      isError = !errorOnSend && error?.first == R.string.reason_code,
      label = { Text(stringResource(R.string.code_hint)) },
      keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.NumberPassword),
    )
    Row(Modifier.fillMaxWidth().padding(top = Space.XS), horizontalArrangement = Arrangement.End) {
      OutlinedButton({ resend() }, Modifier.heightIn(min = 48.dp), enabled = wait == 0 && !sending) {
        if (sending) Spinner(Modifier.size(20.dp), strokeWidth = 2.dp)
        else Text(if (wait > 0) stringResource(R.string.code_wait, wait) else stringResource(R.string.get_code_again))
      }
    }
  }

  // C6-19, C4-18.
  Text(stringResource(if (forTeam) R.string.login_reason_team else R.string.login_reason), Modifier.padding(top = Space.XS), MaterialTheme.colorScheme.onSurfaceVariant)

  val current = state
  val step = (current as? SignInState.Step)?.step
  when {
    awaiting != null -> {
      if (awaiting == CodeKind.BindPhone) {
        OutlinedTextField(
          bindPhone, { typed ->
            bindPhone = typed
            if (errorOnSend) error = null
            // Changing the bound number makes the code/challenge in flight unusable.
            if (awaiting == CodeKind.BindPhone && mainlandPhone(typed) != sentBindPhone) resetChallenge()
          },
          Modifier.fillMaxWidth().padding(top = Space.XS), singleLine = true,
          label = { Text(stringResource(R.string.phone)) }, leadingIcon = { Text("+86", Modifier.padding(start = Space.L)) },
          keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Phone),
        )
      }
      if (awaiting == CodeKind.Login) {
        Row(Modifier.fillMaxWidth().padding(top = Space.L), Arrangement.spacedBy(Space.XS), Alignment.CenterVertically) {
          OutlinedTextField(
            phone, { typed ->
              phone = typed
              if (errorOnSend) error = null
              // Changing the login number makes the old challenge unusable.
              if (mainlandPhone(typed) != sentPhone) resetChallenge()
            },
            Modifier.weight(1f), singleLine = true,
            isError = errorOnSend && error?.first == R.string.reason_phone,
            label = { Text(stringResource(R.string.phone)) }, leadingIcon = { Text("+86", Modifier.padding(start = Space.L)) },
            keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Phone),
          )
          OutlinedButton({ resend() }, Modifier.heightIn(min = 56.dp), enabled = wait == 0 && !sending) {
            if (sending) Spinner(Modifier.size(20.dp), strokeWidth = 2.dp)
            else Text(if (wait > 0) stringResource(R.string.code_wait, wait) else stringResource(R.string.get_code_again))
          }
        }
      }
      if (awaiting == CodeKind.TwoFactor) Text(stringResource(R.string.login_second_factor_title), Modifier.padding(top = Space.L))
      ErrorHere(onSend = true)
      CodeEntry()
      ErrorHere(onSend = false)
      if (busy) Box(Modifier.fillMaxWidth().heightIn(min = 56.dp), contentAlignment = Alignment.Center) { Spinner() }
    }
    step is SignInStep.PhoneRequired -> {
      Text(stringResource(R.string.login_bind_phone_title), Modifier.padding(top = Space.L))
      Row(Modifier.fillMaxWidth().padding(top = Space.XS), Arrangement.spacedBy(Space.XS), Alignment.CenterVertically) {
        OutlinedTextField(
          bindPhone, { bindPhone = it; if (errorOnSend) error = null }, Modifier.weight(1f), singleLine = true,
          label = { Text(stringResource(R.string.phone)) }, leadingIcon = { Text("+86", Modifier.padding(start = Space.L)) },
          keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Phone),
        )
        OutlinedButton(::sendBindCode, Modifier.heightIn(min = 56.dp), enabled = wait == 0 && !sending) {
          if (sending) Spinner(Modifier.size(20.dp), strokeWidth = 2.dp)
          else Text(if (wait > 0) stringResource(R.string.code_wait, wait) else stringResource(R.string.get_code))
        }
      }
      ErrorHere(onSend = true)
      TextButton({ resetChallenge() }, enabled = !busy) { Text(stringResource(R.string.cancel)) }
    }
    step is SignInStep.PasswordRequired -> {
      Text(stringResource(R.string.login_password_title), Modifier.padding(top = Space.L))
      OutlinedTextField(
        password, { password = it; error = null }, Modifier.fillMaxWidth().padding(top = Space.XS), singleLine = true,
        label = { Text(stringResource(R.string.login_password_hint)) },
        visualTransformation = PasswordVisualTransformation(),
        keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Password),
      )
      OutlinedButton({ submitPassword() }, Modifier.heightIn(min = 56.dp).fillMaxWidth().padding(top = Space.XS), enabled = !busy && password.isNotEmpty()) {
        if (busy) Spinner(Modifier.size(20.dp), strokeWidth = 2.dp) else Text(stringResource(R.string.login_password_set))
      }
      ErrorHere(onSend = false)
      TextButton({ resetChallenge() }, enabled = !busy) { Text(stringResource(R.string.cancel)) }
    }
    step is SignInStep.TotpRequired -> {
      Text(stringResource(R.string.login_totp_title), Modifier.padding(top = Space.L))
      TotpEntry()
      ErrorHere(onSend = false)
      RecoveryEntry()
      ErrorHere(onSend = false)
      TextButton({ resetChallenge() }, enabled = !busy) { Text(stringResource(R.string.cancel)) }
    }
    step is SignInStep.PasskeyRequired -> {
      Text(stringResource(R.string.login_totp_title), Modifier.padding(top = Space.L))
      if (passkeysAvailable) {
        OutlinedButton(::verifyPasskey, Modifier.heightIn(min = 56.dp).fillMaxWidth().padding(top = Space.XS), enabled = !busy) {
          if (busy) Spinner(Modifier.size(20.dp), strokeWidth = 2.dp) else Text(stringResource(R.string.login_passkey_button))
        }
      }
      ErrorHere(onSend = false)
      RecoveryEntry()
      ErrorHere(onSend = false)
      TextButton({ resetChallenge() }, enabled = !busy) { Text(stringResource(R.string.cancel)) }
    }
    step is SignInStep.TwoFactorCodeRequired -> {
      Text(stringResource(R.string.login_totp_title), Modifier.padding(top = Space.L))
      OutlinedButton({ sendSecondFactor(step.method) }, Modifier.heightIn(min = 56.dp).fillMaxWidth().padding(top = Space.XS), enabled = !sending && wait == 0) {
        if (sending) Spinner(Modifier.size(20.dp), strokeWidth = 2.dp)
        else Text(
          if (wait > 0) stringResource(R.string.code_wait, wait)
          else stringResource(if (step.method == TwoFactorMethod.EMAIL) R.string.login_second_factor_email else R.string.login_second_factor_sms),
        )
      }
      ErrorHere(onSend = true)
      RecoveryEntry()
      ErrorHere(onSend = false)
      TextButton({ resetChallenge() }, enabled = !busy) { Text(stringResource(R.string.cancel)) }
    }
    step is SignInStep.TwoFactorChoice -> {
      Text(stringResource(R.string.login_choose_second_factor), Modifier.padding(top = Space.L))
      if (chosen == TwoFactorMethod.TOTP || chosen == null && TwoFactorMethod.TOTP in step.methods) {
        if (chosen == TwoFactorMethod.TOTP) TotpEntry()
        else OutlinedButton({ chosen = TwoFactorMethod.TOTP }, Modifier.heightIn(min = 56.dp).fillMaxWidth().padding(top = Space.XS)) {
          Text(stringResource(R.string.login_second_factor_totp))
        }
      }
      if (TwoFactorMethod.PASSKEY in step.methods && passkeysAvailable) {
        OutlinedButton(::verifyPasskey, Modifier.heightIn(min = 56.dp).fillMaxWidth().padding(top = Space.XS), enabled = !busy) {
          if (busy) Spinner(Modifier.size(20.dp), strokeWidth = 2.dp) else Text(stringResource(R.string.login_second_factor_passkey))
        }
      }
      if (TwoFactorMethod.SMS in step.methods) {
        OutlinedButton({ sendSecondFactor(TwoFactorMethod.SMS) }, Modifier.heightIn(min = 56.dp).fillMaxWidth().padding(top = Space.XS), enabled = !sending && wait == 0) {
          if (sending) Spinner(Modifier.size(20.dp), strokeWidth = 2.dp)
          else Text(if (wait > 0) stringResource(R.string.code_wait, wait) else stringResource(R.string.login_second_factor_sms))
        }
      }
      if (TwoFactorMethod.EMAIL in step.methods) {
        OutlinedButton({ sendSecondFactor(TwoFactorMethod.EMAIL) }, Modifier.heightIn(min = 56.dp).fillMaxWidth().padding(top = Space.XS), enabled = !sending && wait == 0) {
          if (sending) Spinner(Modifier.size(20.dp), strokeWidth = 2.dp)
          else Text(if (wait > 0) stringResource(R.string.code_wait, wait) else stringResource(R.string.login_second_factor_email))
        }
      }
      ErrorHere(onSend = false)
      ErrorHere(onSend = true)
      RecoveryEntry()
      ErrorHere(onSend = false)
      TextButton({ resetChallenge() }, enabled = !busy) { Text(stringResource(R.string.cancel)) }
    }
    current is SignInState.ProvisionFailed -> {
      val retryable = current.error.code != "reauth_required" && current.error.code != "account_deleted"
      PageError(
        context.errorText(R.string.result_login_failed, current.error.code),
        if (!busy && retryable) ({ runOp(false) { signIn.retryProvision() } }) else null,
        Modifier.padding(top = Space.L),
      )
      if (busy) Box(Modifier.fillMaxWidth().heightIn(min = 56.dp), contentAlignment = Alignment.Center) { Spinner() }
      TextButton({ resetChallenge() }, enabled = !busy) { Text(stringResource(R.string.cancel)) }
    }
    else -> {
      // Terms and consent, then the number and 获取验证码.
      terms?.let { t ->
        Row(Modifier.fillMaxWidth().padding(top = Space.L), verticalAlignment = Alignment.CenterVertically) {
          Checkbox(accepted, { accepted = it }, enabled = !sending)
          Column(Modifier.weight(1f)) {
            Text(stringResource(R.string.login_terms_agree), style = MaterialTheme.typography.bodySmall)
            Row(verticalAlignment = Alignment.CenterVertically) {
              Text(
                stringResource(R.string.login_terms_terms), Modifier.clickable(role = Role.Button) { runCatching { uri.openUri(t.termsUrl) } },
                color = MaterialTheme.colorScheme.primary, style = MaterialTheme.typography.bodySmall,
              )
              Text(stringResource(R.string.login_terms_and), Modifier.padding(horizontal = Space.XXS), style = MaterialTheme.typography.bodySmall)
              Text(
                stringResource(R.string.login_terms_privacy), Modifier.clickable(role = Role.Button) { runCatching { uri.openUri(t.privacyUrl) } },
                color = MaterialTheme.colorScheme.primary, style = MaterialTheme.typography.bodySmall,
              )
            }
          }
        }
      } ?: termsError?.let { code ->
        PageError(stringResource(reasonOf(code)), { termsTries++ }, Modifier.padding(top = Space.L))
      }
      Row(Modifier.fillMaxWidth().padding(top = Space.L), Arrangement.spacedBy(Space.XS), Alignment.CenterVertically) {
        OutlinedTextField(
          phone, { typed ->
            phone = typed
            if (errorOnSend) error = null
          }, Modifier.weight(1f), singleLine = true,
          isError = errorOnSend && error?.first == R.string.reason_phone,
          label = { Text(stringResource(R.string.phone)) }, leadingIcon = { Text("+86", Modifier.padding(start = Space.L)) },
          keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Phone),
        )
        OutlinedButton(::startCode, Modifier.heightIn(min = 56.dp), enabled = wait == 0 && !sending && terms != null && accepted) {
          if (sending) Spinner(Modifier.size(20.dp), strokeWidth = 2.dp)
          else Text(if (wait > 0) stringResource(R.string.code_wait, wait) else stringResource(if (sent) R.string.get_code_again else R.string.get_code))
        }
      }
      ErrorHere(onSend = true)
      if (busy) Box(Modifier.fillMaxWidth().heightIn(min = 56.dp), contentAlignment = Alignment.Center) { Spinner() }
    }
  }
}

/**
 * C6-24…30: what a failed 获取验证码 ([sending]) or 登录 says in the page, and whether it gets 重试: only the server's
 * fault does. Its own reasons say it all; anything else is the server's (CS-07).
 */
internal fun loginError(code: String?, sending: Boolean): Pair<Int, Boolean> = when (code) {
  "invalid_phone", "wrong_code", "sms_too_frequent", "rate_limited", "offline" -> reasonOf(code) to false
  "invalid_session" -> R.string.login_failed_server to false
  "sms_unavailable" -> R.string.reason_sms_unavailable to true
  "password_invalid" -> R.string.login_password_invalid to false
  "unsupported_step" -> R.string.login_upgrade_required to false
  "passkey_unavailable" -> R.string.login_passkey_unavailable to false
  "passkey_rejected" -> R.string.login_failed_server to true
  "login_method_not_allowed" -> R.string.login_method_not_allowed to false
  "no_login_method" -> R.string.login_no_method to false
  "application_access_denied" -> R.string.login_access_denied to false
  "registration_closed" -> R.string.login_registration_closed to false
  else -> (if (sending) R.string.reason_sms_unavailable else R.string.login_failed_server) to true
}

/**
 * 注销账号 (C6-47, C6-48): what goes and what stays, one icon line each, then 再点一次注销, spinning while it runs.
 * Offline it isn't greyed out: pressed, it says why in the sheet, with 重试.
 */
@Composable
private fun DeleteAccountSheet(delete: suspend () -> Unit, onDeleted: () -> Unit, onCancel: () -> Unit, modifier: Modifier) {
  val context = LocalContext.current
  val scope = rememberCoroutineScope()
  var busy by remember { mutableStateOf(false) }
  var error by remember { mutableStateOf<String?>(null) }
  fun go() {
    busy = true
    error = null
    scope.launch {
      runCatching { withContext(Dispatchers.IO) { delete() } }.onSuccess { onDeleted() }.onFailure { error = context.errorText(R.string.result_delete_account_failed, it.errorCode) }
      busy = false
    }
  }
  ActionSheet(stringResource(R.string.delete_account), modifier, onCancel) {
    Text(stringResource(R.string.delete_only_trail_echo), Modifier.padding(bottom = Space.XS), style = MaterialTheme.typography.bodyLarge)
    for ((icon, text) in listOf(
      R.drawable.cloud_off_wght500_24px to R.string.delete_cloud,
      R.drawable.public_wght500_24px to R.string.delete_public,
      R.drawable.group_wght500_24px to R.string.delete_team,
      R.drawable.route_wght500_24px to R.string.delete_local_kept,
    )) Row(Modifier.fillMaxWidth().heightIn(min = 48.dp), verticalAlignment = Alignment.CenterVertically) {
      Icon(icon, null, tint = MaterialTheme.colorScheme.onSurfaceVariant)
      Text(stringResource(text), Modifier.padding(start = Space.M))
    }
    error?.let { PageError(it, ::go) }
    TapAgain(stringResource(R.string.delete_confirm), stringResource(R.string.delete_armed), Modifier.align(Alignment.End), busy = busy, onConfirm = ::go)
  }
}

/** A row of [label] and its [value], with › when it opens something ([onClick]); ≥ 56 dp (§8.6 第 2 条). */
@Composable
private fun ValueRow(label: String, value: String, onClick: (() -> Unit)? = null) = Row(
  Modifier.fillMaxWidth().heightIn(min = 56.dp).then(if (onClick != null) Modifier.clickable(onClick = onClick) else Modifier),
  verticalAlignment = Alignment.CenterVertically,
) {
  Text(label, Modifier.weight(1f))
  Text(value, color = MaterialTheme.colorScheme.onSurfaceVariant)
  if (onClick != null) Icon(R.drawable.chevron_right_wght500_24px, null, tint = MaterialTheme.colorScheme.onSurfaceVariant)
}

/**
 * 昵称 (C6-37, C6-38): the field with its count; blank or over 12 can't be saved. Saving needs the network: no
 * greying out offline, a failure says so in the sheet with 重试. Saved, it closes ([onSaved]) without a 提示条.
 */
@Composable
private fun NicknameSheet(initial: String, save: suspend (String) -> Unit, onSaved: (String) -> Unit, onCancel: () -> Unit, modifier: Modifier) {
  val context = LocalContext.current
  val scope = rememberCoroutineScope()
  var draft by rememberSaveable { mutableStateOf(initial) }
  var busy by remember { mutableStateOf(false) }
  var error by remember { mutableStateOf<String?>(null) }
  val name = nicknameOf(draft)
  fun submit() {
    val n = name ?: return
    busy = true
    error = null
    scope.launch {
      runCatching { withContext(Dispatchers.IO) { save(n) } }.onSuccess { onSaved(n) }.onFailure { error = context.errorText(R.string.result_save_failed, it.errorCode) }
      busy = false
    }
  }
  ActionSheet(stringResource(R.string.nickname), modifier, onCancel, stringResource(R.string.save), name != null && !busy, ::submit) {
    val count = nicknameLength(draft.trim())
    OutlinedTextField(
      draft, { draft = it; error = null }, Modifier.fillMaxWidth(), singleLine = true, isError = count > MAX_NICKNAME,
      label = { Text(stringResource(R.string.nickname)) },
      supportingText = { Text(stringResource(R.string.nickname_count, count, MAX_NICKNAME)) },
    )
    error?.let { PageError(it, ::submit) }
  }
}
