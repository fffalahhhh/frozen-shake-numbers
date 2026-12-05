// Firebase phone auth, loaded only by the sign-in screen (dynamic import).
// This web config is public by design; access is limited by Firebase's
// authorized domains + SMS region policy and by the backend's phone allowlist.
import { initializeApp } from 'firebase/app'
import { getAuth } from 'firebase/auth'
export { RecaptchaVerifier, signInWithPhoneNumber, signOut } from 'firebase/auth'

export const auth = getAuth(initializeApp({
  apiKey: 'AIzaSyDEa4EF4xGhURk31MKpa_XfYrU-bfjDyj0',
  authDomain: 'frozen-shake.firebaseapp.com',
  projectId: 'frozen-shake',
  appId: '1:1024890565745:web:5191c895aabb26e922d7d0',
}))
auth.useDeviceLanguage()
