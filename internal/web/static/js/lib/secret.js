// Champ secret (clé API, phrase de passe) : type="password" fait proposer au navigateur
// d'enregistrer la valeur, autocomplete="off" compris. Un champ texte masqué par le style ne
// le déclenche pas ; navigateur sans ce style : retour à password, jamais en clair. Le
// correcteur est coupé : il peut envoyer le texte à un service en ligne.
const masks = CSS.supports('-webkit-text-security', 'disc');

export const secret = (hidden = true) => ({
  type: hidden && !masks ? 'password' : 'text',
  class: hidden ? 'secret' : '',
  autocomplete: 'off', autocapitalize: 'off', autocorrect: 'off', spellcheck: false,
});
